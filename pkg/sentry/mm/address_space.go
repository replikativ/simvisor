// Copyright 2018 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mm

import (
	"fmt"
	"time"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sync"
)

// AddressSpace returns the platform.AddressSpace bound to mm.
//
// Preconditions: mm.users != 0.
func (mm *MemoryManager) AddressSpace() platform.AddressSpace {
	return mm.as
}

// PrepareForPtrace prepares mm for ptrace access, preserving this state
// across fork and restore.
//
// Preconditions: The caller must hold a user reference on mm.
func (mm *MemoryManager) PrepareForPtrace(ctx context.Context) error {
	if err := mm.AddressSpace().PrepareForPtrace(ctx, mm); err != nil {
		return err
	}

	mm.activeMu.Lock()
	mm.syscallPatchingDisabled = true
	mm.activeMu.Unlock()
	return nil
}

// UserModifiedGS notifies the address space that the user has modified the GS
// register.
func (mm *MemoryManager) UserModifiedGS(ctx context.Context) error {
	as := mm.AddressSpace()
	if err := as.UserModifiedGS(ctx, mm); err != nil {
		return err
	}

	mm.activeMu.Lock()
	mm.syscallPatchingDisabled = true
	mm.activeMu.Unlock()
	return nil
}

// sharedFaultPlan is a hint for a single fault. Its zero value uses
// ordinary mapping. A reader may borrow within window, falling back to
// ordinary mapping on refusal. Without a reader, window is a local batch.
type sharedFaultPlan struct {
	reader pgalloc.LayerViewSpace
	window hostarch.AddrRange
}

// planSharedFaultLocked limits both choices to the current VMA and PMA.
// The VMA is shared and the loader supports checkpoint views.
// The loader decides whether a view can actually be installed.
//
// +checklocksread:mm.mappingMu
// +checklocks:mm.activeMu
func (mm *MemoryManager) planSharedFaultLocked(vseg vmaIterator, pseg pmaIterator, page hostarch.AddrRange, at hostarch.AccessType) sharedFaultPlan {
	v := vseg.ValuePtr()
	if (at != hostarch.Read && !at.Write) || !mm.mf.TracksChanges() || mm.p.MapUnit() != 0 {
		return sharedFaultPlan{}
	}
	src, ok := v.mappable.(memmap.SharedViewSource)
	if !ok || !src.SupportsSharedViews() {
		return sharedFaultPlan{}
	}
	p := pseg.ValuePtr()
	if p.private || p.needCOW || p.file != mm.mf || p.effectivePerms.Execute {
		return sharedFaultPlan{}
	}
	as, ok := mm.as.(pgalloc.LayerViewSpace)
	if !ok {
		return sharedFaultPlan{}
	}
	window := vseg.Range().Intersect(pseg.Range())
	if at == hostarch.Read && p.effectivePerms.Read {
		return sharedFaultPlan{reader: as, window: window}
	}
	if at.Write && p.effectivePerms.Write && mm.faultCooldown.Load() == 0 {
		return sharedFaultPlan{window: mm.writeStream.next(page, window, hostarch.Addr(mm.mf.AsyncLoadUnit()))}
	}
	return sharedFaultPlan{}
}

// sharedWriteStream tracks the span of adjacent write-fault windows.
// A stale prediction can only change read-ahead within the current mapping.
type sharedWriteStream struct {
	span hostarch.AddrRange
}

// next returns an empty range for ordinary fault handling. Grow the next
// mapping up to half the contiguous span, rounded down to a load unit.
// This leaves short bursts at the normal size. Gaps reset the span.
// Bound speculation even for long runs of strided writes.
func (s *sharedWriteStream) next(page, window hostarch.AddrRange, unit hostarch.Addr) hostarch.AddrRange {
	const maxBatch = 1 << 20
	if unit == 0 || unit >= maxBatch {
		return hostarch.AddrRange{}
	}
	forward := page.Start == s.span.End
	if s.span.Length() == 0 || !window.IsSupersetOf(s.span) || (!forward && page.End != s.span.Start) {
		start := page.Start &^ (unit - 1)
		s.span = hostarch.AddrRange{max(start, window.Start), start + min(unit, window.End-start)}
		return hostarch.AddrRange{}
	}
	size := min(hostarch.Addr(s.span.Length())/2, maxBatch)
	size = max(unit, size&^(unit-1))
	var batch hostarch.AddrRange
	if forward {
		batch = hostarch.AddrRange{page.Start, page.Start + min(window.End-page.Start, size)}
		s.span.End = batch.End
	} else {
		batch = hostarch.AddrRange{page.End - min(page.End-window.Start, size), page.End}
		s.span.Start = batch.Start
	}
	if size == unit {
		return hostarch.AddrRange{}
	}
	return batch
}

// mapSharedFaultLocked installs the mapping for one fault. A refused read view
// must use the normal map unit, never the speculative borrowing window.
//
// +checklocksread:mm.activeMu
func (mm *MemoryManager) mapSharedFaultLocked(ctx context.Context, pseg pmaIterator, page hostarch.AddrRange, plan sharedFaultPlan) error {
	if plan.reader == nil {
		return mm.mapASRangeLocked(ctx, pseg, plan.window, memmap.PlatformEffectDefault, false /* allowOvermap */)
	}
	if !mm.mf.TrySharedView(plan.reader, plan.window, pseg.fileRangeOf(plan.window), page.Start) {
		return mm.mapASLocked(ctx, pseg, page, memmap.PlatformEffectDefault)
	}
	if ctx.Killed() {
		return linuxerr.EINTR
	}
	return nil
}

// mapASLocked maps addresses in ar into mm.as.
//
// Preconditions:
//   - ar.Length() != 0.
//   - ar must be page-aligned.
//   - pseg == mm.pmas.LowerBoundSegment(ar.Start).
//
// +checklocksread:mm.activeMu
func (mm *MemoryManager) mapASLocked(ctx context.Context, pseg pmaIterator, ar hostarch.AddrRange, platformEffect memmap.MMapPlatformEffect) error {
	return mm.mapASRangeLocked(ctx, pseg, ar, platformEffect, platformEffect == memmap.PlatformEffectDefault)
}

// mapASRangeLocked is like mapASLocked, but can suppress speculative
// overmapping without changing the source of the mapping.
//
// +checklocksread:mm.activeMu
func (mm *MemoryManager) mapASRangeLocked(ctx context.Context, pseg pmaIterator, ar hostarch.AddrRange, platformEffect memmap.MMapPlatformEffect, allowOvermap bool) error {
	if platformEffect == memmap.PlatformEffectCommit && ar.Length() > (1<<30) {
		// FIXME(b/445932215, b/445939339): Don't precommit very large ranges
		// via platform.AddressSpace.MapFile() for now, since holding locks
		// while doing so causes problems.
		platformEffect = memmap.PlatformEffectPopulate
	}
	// By default, map entire pmas at a time, under the assumption that there
	// is no cost to mapping more of a pma than necessary.
	mapAR := hostarch.AddrRange{0, ^hostarch.Addr(hostarch.PageSize - 1)}
	setMapUnit := func(mapUnit uint64) {
		mapMask := hostarch.Addr(mapUnit - 1)
		mapAR.Start = ar.Start &^ mapMask
		// If rounding ar.End up overflows, just keep the existing mapAR.End.
		if end := (ar.End + mapMask) &^ mapMask; end >= ar.End {
			mapAR.End = end
		}
	}
	if !allowOvermap {
		// When explicitly committing, only map ar, since overmapping may incur
		// unexpected resource usage. When explicitly populating, do the same
		// since an underlying device file may be sensitive to the mapped
		// range.
		mapAR = ar
	} else if mapUnit := mm.p.MapUnit(); mapUnit != 0 {
		// Limit the range we map to ar, aligned to mapUnit.
		setMapUnit(mapUnit)
	} else if mf, ok := pseg.ValuePtr().file.(*pgalloc.MemoryFile); ok {
		// While async page loading is in progress, avoid calling
		// platform.AddressSpace.MapFile() => mf.DataFD() with unnecessarily
		// large ranges, resulting in unnecessarily long waits.
		if unit := mf.AsyncLoadUnit(); unit != 0 {
			setMapUnit(unit)
		}
	}
	if checkInvariants {
		if !mapAR.IsSupersetOf(ar) {
			panic(fmt.Sprintf("mapAR %#v is not a superset of ar %#v", mapAR, ar))
		}
	}

	// Since this checks ar.End and not mapAR.End, we will never map a pma that
	// is not required.
	for pseg.Ok() && pseg.Start() < ar.End {
		pma := pseg.ValuePtr()
		pmaAR := pseg.Range()
		pmaMapAR := pmaAR.Intersect(mapAR)
		perms := pma.effectivePerms
		if pma.needCOW {
			perms.Write = false
		}
		if mm.canMapLayers(pma, perms) && platformEffect == memmap.PlatformEffectDefault {
			limit := pmaMapAR.End
			if allowOvermap {
				limit = pseg.End()
			}
			if err := mm.mapPrivateLayersLocked(pseg, pmaMapAR, perms, limit); err != nil {
				return err
			}
		} else if perms.Any() { // MapFile precondition
			// If the length of the mapping exceeds singleMapThreshold, call
			// AddressSpace.MapFile() on singleMapThreshold-aligned chunks so
			// we can check ctx.Killed() reasonably frequently.
			const singleMapThreshold = 1 << 30
			if pmaMapAR.Length() <= singleMapThreshold {
				if err := mm.as.MapFile(pmaMapAR.Start, pma.file, pseg.fileRangeOf(pmaMapAR), perms, platformEffect == memmap.PlatformEffectCommit); err != nil {
					return err
				}
				if ctx.Killed() {
					return linuxerr.EINTR
				}
			} else {
				for windowStart := pmaMapAR.Start &^ (singleMapThreshold - 1); windowStart < pmaMapAR.End; windowStart += singleMapThreshold {
					windowAR := hostarch.AddrRange{windowStart, windowStart + singleMapThreshold}
					thisMapAR := pmaMapAR.Intersect(windowAR)
					if err := mm.as.MapFile(thisMapAR.Start, pma.file, pseg.fileRangeOf(thisMapAR), perms, platformEffect == memmap.PlatformEffectCommit); err != nil {
						return err
					}
					if ctx.Killed() {
						return linuxerr.EINTR
					}
				}
			}
		}
		pseg = pseg.NextSegment()
	}
	return nil
}

// canMapLayers returns true if pages of pma that have not been loaded can be
// mapped from the checkpoint that has them, instead of loading them.
func (mm *MemoryManager) canMapLayers(pma *pma, perms hostarch.AccessType) bool {
	return pma.private && pma.needCOW && mm.mf.TracksChanges() &&
		// Only map for reading. The filesystem that has the checkpoint may
		// not allow execution.
		perms.Read && !perms.Write && !perms.Execute &&
		// Platforms that limit the size of mappings use File.MapInternal().
		mm.p.MapUnit() == 0
}

// mapPrivateLayersLocked maps ar, which is in pseg, from mm.mf and the
// checkpoint that has pages that are not loaded. It may map more than ar, as
// far as limit if this does not load pages.
//
// +checklocksread:mm.activeMu
func (mm *MemoryManager) mapPrivateLayersLocked(pseg pmaIterator, ar hostarch.AddrRange, perms hostarch.AccessType, limit hostarch.Addr) error {
	for ar.Start < ar.End {
		// Map all that follows and is contiguous in the checkpoint.
		file, fr := mm.mf.UnloadedLayer(pseg.fileRangeOf(hostarch.AddrRange{ar.Start, limit}))
		if file == nil {
			file = mm.mf
			fr.End = min(fr.End, fr.Start+uint64(ar.Length()))
		}
		if err := mm.as.MapFile(ar.Start, file, fr, perms, false /* precommit */); err != nil {
			return err
		}
		ar.Start += hostarch.Addr(fr.Length())
	}
	return nil
}

// retryFaultLocked handles a failed platform mapping on a user fault.
// Return the original error if there is no safe retry.
//
// +checklocksread:mm.activeMu
func (mm *MemoryManager) retryFaultLocked(ctx context.Context, pseg pmaIterator, ar hostarch.AddrRange, err error) error {
	as, ok := mm.as.(platform.EvictableAddressSpace)
	if !ok {
		return err
	}
	switch file := pseg.ValuePtr().file.(type) {
	case *pgalloc.MemoryFile:
		if mm.faultCooldown.CompareAndSwap(0, faultsBeforeEviction) {
			mm.evictMappingsLocked(as)
		} else if pseg.Range().Length() == ar.Length() {
			return err
		}
		// Even without eviction, one page of a large PMA may fit.
		// Avoid mapping later windows that could fail again.
		return mm.mapASRangeLocked(ctx, pseg, ar, memmap.PlatformEffectDefault, false /* allowOvermap */)
	case memmap.RetryableFile:
		// Preserve the original alignment, including for hugetlbfs.
		if file.CanRetryMapping() && mm.faultCooldown.CompareAndSwap(0, faultsBeforeEviction) {
			mm.evictMappingsLocked(as)
			return mm.mapASLocked(ctx, pseg, ar, memmap.PlatformEffectDefault)
		}
	}
	return err
}

var evictionLogger = sync.OnceValue(func() log.Logger {
	return log.BasicRateLimitedLogger(time.Minute)
})

// evictMappingsLocked drops only platform mappings. PMAs keep their file
// references, permissions and copy-on-write state. Leave host files alone.
// Even regular files, e.g. hugetlbfs, may have alignment requirements.
//
// +checklocksread:mm.activeMu
func (mm *MemoryManager) evictMappingsLocked(as platform.EvictableAddressSpace) {
	evictionLogger().Warningf("PERF: Host mapping operation failed with ENOMEM. Evicting refaultable mappings. Check vm.max_map_count.")
	// As in invalidateLocked, include gaps between PMAs to reduce host
	// calls for sparse mappings. Stop at every other kind of backing file.
	var run hostarch.AddrRange
	for seg := mm.pmas.FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
		if _, ok := seg.ValuePtr().file.(*pgalloc.MemoryFile); ok {
			if run.Length() == 0 {
				run.Start = seg.Start()
			}
			run.End = seg.End()
		} else if run.Length() != 0 {
			as.Evict(run)
			run = hostarch.AddrRange{}
		}
	}
	if run.Length() != 0 {
		as.Evict(run)
	}
}

// unmapASLocked removes all AddressSpace mappings for addresses in ar.
//
// +checklocks:mm.activeMu
func (mm *MemoryManager) unmapASLocked(ar hostarch.AddrRange) {
	if ar.Length() == 0 {
		return
	}
	if mm.as == nil {
		// Being called from mm.DecUsers() after AddressSpace release.
		return
	}
	// unmapASLocked doesn't require vmas or pmas to exist for ar, so it can be
	// passed ranges that include addresses that can't be mapped by the
	// application.
	ar = ar.Intersect(mm.applicationAddrRange())
	if as, ok := mm.as.(pgalloc.LayerViewSpace); ok && ar.Length() != 0 {
		ar = mm.mf.SharedUnmapRange(as, ar)
		defer mm.mf.ForgetSharedViews(as, ar)
	}
	if as, ok := mm.as.(platform.EvictableAddressSpace); ok {
		// An explicit invalidation may free space for future faults.
		if mm.faultCooldown.Load() != 0 {
			mm.faultCooldown.Store(0)
		}
		if as.TryUnmap(ar) {
			return
		}
		// Even an unmap may need an extra host mapping to split a range.
		// Eviction is best-effort, but this invalidation is mandatory.
		mm.evictMappingsLocked(as)
	}
	mm.as.Unmap(ar.Start, uint64(ar.Length()))
}
