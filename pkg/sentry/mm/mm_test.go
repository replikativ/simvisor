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
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/memutil"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/limits"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/state/stateio"
	"gvisor.dev/gvisor/pkg/sentry/usage"
	"gvisor.dev/gvisor/pkg/usermem"
)

// Typed versions of hostarch.PageSize, which is not a constant on all
// architectures.
var (
	pageSize     = uint64(hostarch.PageSize)
	pageSizeAddr = hostarch.Addr(hostarch.PageSize)
	pageSizeInt  = int(hostarch.PageSize)
)

func testMemoryManagerWithMmapDirection(ctx context.Context, t *testing.T, mmapDirection arch.MmapDirection) *MemoryManager {
	p := platform.FromContext(ctx)
	mm, err := NewMemoryManager(p, pgalloc.MemoryFileFromContext(ctx))
	if err != nil {
		t.Fatalf("failed to create MemoryManager: %s", err)
	}
	minAddr, ok := p.MinUserAddress().RoundUp()
	if !ok {
		t.Fatalf("MinUserAddress %#x overflows when rounded up", p.MinUserAddress())
	}
	maxAddr := p.MaxUserAddress().RoundDown()
	mm.layout = arch.MmapLayout{
		MinAddr:          minAddr,
		MaxAddr:          maxAddr,
		BottomUpBase:     minAddr,
		TopDownBase:      maxAddr,
		DefaultDirection: mmapDirection,
	}
	return mm
}

func testMemoryManager(ctx context.Context, t *testing.T) *MemoryManager {
	return testMemoryManagerWithMmapDirection(ctx, t, arch.MmapBottomUp)
}

// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) realUsageAS() uint64 {
	mm.mappingMu.RLock()
	defer mm.mappingMu.RUnlock()
	return uint64(mm.vmas.Span())
}

func TestUsageASUpdates(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:  2 * pageSize,
		Private: true,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	realUsage := mm.realUsageAS()
	if got := mm.VirtualMemorySize(); got != realUsage {
		t.Fatalf("usageAS believes %v bytes are mapped; %v bytes are actually mapped", got, realUsage)
	}

	mm.MUnmap(ctx, addr, pageSize)
	realUsage = mm.realUsageAS()
	if got := mm.VirtualMemorySize(); got != realUsage {
		t.Fatalf("usageAS believes %v bytes are mapped; %v bytes are actually mapped", got, realUsage)
	}
}

// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) realDataAS() uint64 {
	mm.mappingMu.RLock()
	defer mm.mappingMu.RUnlock()
	var sz uint64
	for seg := mm.vmas.FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
		vma := seg.ValuePtr()
		if vma.isPrivateDataLocked() {
			sz += uint64(seg.Range().Length())
		}
	}
	return sz
}

func TestDataASUpdates(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   3 * pageSize,
		Private:  true,
		Perms:    hostarch.Write,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	if mm.VirtualDataSize() == 0 {
		t.Fatalf("dataAS is 0, wanted not 0")
	}
	realDataAS := mm.realDataAS()
	if got := mm.VirtualDataSize(); got != realDataAS {
		t.Fatalf("dataAS believes %v bytes are mapped; %v bytes are actually mapped", got, realDataAS)
	}

	mm.MUnmap(ctx, addr, pageSize)
	realDataAS = mm.realDataAS()
	if got := mm.VirtualDataSize(); got != realDataAS {
		t.Fatalf("dataAS believes %v bytes are mapped; %v bytes are actually mapped", got, realDataAS)
	}

	mm.MProtect(addr+pageSizeAddr, pageSize, hostarch.Read, false)
	realDataAS = mm.realDataAS()
	if got := mm.VirtualDataSize(); got != realDataAS {
		t.Fatalf("dataAS believes %v bytes are mapped; %v bytes are actually mapped", got, realDataAS)
	}

	mm.MRemap(ctx, addr+2*pageSizeAddr, pageSize, 2*pageSize, MRemapOpts{
		Move: MRemapMayMove,
	})
	realDataAS = mm.realDataAS()
	if got := mm.VirtualDataSize(); got != realDataAS {
		t.Fatalf("dataAS believes %v bytes are mapped; %v bytes are actually mapped", got, realDataAS)
	}
}

// TestMRemapCopyOntoSource checks mremap(addr, 0, n, MREMAP_MAYMOVE |
// MREMAP_FIXED, addr): unmapping the destination removes the source vma, so
// MRemap must fail with EFAULT. The mapping is shared, because a private
// mapping cannot be copied.
func TestMRemapCopyOntoSource(t *testing.T) {
	for _, test := range []struct {
		name    string
		oldSize uint64
	}{
		{
			name:    "zero",
			oldSize: 0,
		},
		{
			// Rounds up to 0, as in Linux.
			name:    "rounds up to zero",
			oldSize: 0xfffffffffffff001,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			mm := testMemoryManager(ctx, t)
			defer mm.DecUsers(ctx)

			addr, err := mm.MMap(ctx, memmap.MMapOpts{
				Length:   pageSize,
				Perms:    hostarch.ReadWrite,
				MaxPerms: hostarch.AnyAccess,
			})
			if err != nil {
				t.Fatalf("MMap got err %v want nil", err)
			}

			newAddr, err := mm.MRemap(ctx, addr, test.oldSize, pageSize, MRemapOpts{
				Move:    MRemapMustMove,
				NewAddr: addr,
			})
			if !linuxerr.Equals(linuxerr.EFAULT, err) {
				t.Errorf("MRemap got (%#x, %v), want (_, EFAULT)", newAddr, err)
			}
		})
	}
}

// TestMRemapCopyPrivateOntoSource checks that a copy of a private mapping
// fails with EINVAL before the destination is unmapped.
func TestMRemapCopyPrivateOntoSource(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}

	newAddr, err := mm.MRemap(ctx, addr, 0, pageSize, MRemapOpts{
		Move:    MRemapMustMove,
		NewAddr: addr,
	})
	if !linuxerr.Equals(linuxerr.EINVAL, err) {
		t.Errorf("MRemap got (%#x, %v), want (_, EINVAL)", newAddr, err)
	}
	ar, _ := addr.ToRange(pageSize)
	if got := mm.VirtualMemorySizeRange(ar); got != pageSize {
		t.Errorf("%d bytes are mapped at the source after MRemap failed, want %d", got, pageSize)
	}
}

func TestBrkDataLimitUpdates(t *testing.T) {
	limitSet := limits.NewLimitSet()
	limitSet.Set(limits.Data, limits.Limit{}, true /* privileged */) // zero RLIMIT_DATA

	ctx := contexttest.WithLimitSet(contexttest.Context(t), limitSet)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	// Try to extend the brk by one page and expect doing so to fail.
	oldBrk, _ := mm.Brk(ctx, 0)
	if newBrk, _ := mm.Brk(ctx, oldBrk+pageSizeAddr); newBrk != oldBrk {
		t.Errorf("brk() increased data segment above RLIMIT_DATA (old brk = %#x, new brk = %#x", oldBrk, newBrk)
	}
}

// TestIOAfterUnmap ensures that IO fails after unmap.
func TestIOAfterUnmap(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Private:  true,
		Perms:    hostarch.Read,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}

	// IO works before munmap.
	b := make([]byte, 1)
	n, err := mm.CopyIn(ctx, addr, b, usermem.IOOpts{})
	if err != nil {
		t.Errorf("CopyIn got err %v want nil", err)
	}
	if n != 1 {
		t.Errorf("CopyIn got %d want 1", n)
	}

	err = mm.MUnmap(ctx, addr, pageSize)
	if err != nil {
		t.Fatalf("MUnmap got err %v want nil", err)
	}

	n, err = mm.CopyIn(ctx, addr, b, usermem.IOOpts{})
	if !linuxerr.Equals(linuxerr.EFAULT, err) {
		t.Errorf("CopyIn got err %v want EFAULT", err)
	}
	if n != 0 {
		t.Errorf("CopyIn got %d want 0", n)
	}
}

// TestIOAfterMProtect tests IO interaction with mprotect permissions.
func TestIOAfterMProtect(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}

	// Writing works before mprotect.
	b := make([]byte, 1)
	n, err := mm.CopyOut(ctx, addr, b, usermem.IOOpts{})
	if err != nil {
		t.Errorf("CopyOut got err %v want nil", err)
	}
	if n != 1 {
		t.Errorf("CopyOut got %d want 1", n)
	}

	err = mm.MProtect(addr, pageSize, hostarch.Read, false)
	if err != nil {
		t.Errorf("MProtect got err %v want nil", err)
	}

	// Without IgnorePermissions, CopyOut should no longer succeed.
	n, err = mm.CopyOut(ctx, addr, b, usermem.IOOpts{})
	if !linuxerr.Equals(linuxerr.EFAULT, err) {
		t.Errorf("CopyOut got err %v want EFAULT", err)
	}
	if n != 0 {
		t.Errorf("CopyOut got %d want 0", n)
	}

	// With IgnorePermissions, CopyOut should succeed despite mprotect.
	n, err = mm.CopyOut(ctx, addr, b, usermem.IOOpts{
		IgnorePermissions: true,
	})
	if err != nil {
		t.Errorf("CopyOut got err %v want nil", err)
	}
	if n != 1 {
		t.Errorf("CopyOut got %d want 1", n)
	}
}

// TestAIOPrepareAfterDestroy tests that AIOContext should not be able to be
// prepared after destruction.
func TestAIOPrepareAfterDestroy(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	id, _, err := mm.NewAIOContext(ctx, 1, new(atomicbitops.Int32))
	if err != nil {
		t.Fatalf("mm.NewAIOContext got err %v want nil", err)
	}
	aioCtx, err := mm.LookupAIOContext(ctx, id)
	if err != nil {
		t.Fatalf("AIOContext not found")
	}
	mm.DestroyAIOContext(ctx, id)

	// Prepare should fail because aioCtx should be destroyed.
	if err := aioCtx.Prepare(); !linuxerr.Equals(linuxerr.EINVAL, err) {
		t.Errorf("aioCtx.Prepare got err %v want nil", err)
	} else if err == nil {
		aioCtx.CancelPendingRequest()
	}
}

func TestAIOCopyMappingRejectsGrowth(t *testing.T) {
	ring := aioMappable{fr: memmap.FileRange{End: 2 * pageSize}}
	src := hostarch.AddrRange{Start: pageSizeAddr, End: 2 * pageSizeAddr}
	dst := hostarch.AddrRange{Start: 3 * pageSizeAddr, End: 5 * pageSizeAddr}
	if err := ring.CopyMapping(context.Background(), nil, src, dst, 0, true); !linuxerr.Equals(linuxerr.EFAULT, err) {
		t.Errorf("CopyMapping with a shorter source: got %v, want EFAULT", err)
	}
}

// Moving a ring into another ring's range does not transfer registry ownership.
func TestAIOContextRegistry(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	var reserved atomicbitops.Int32
	addr, first, err := mm.NewAIOContext(ctx, uint32(pageSizeInt/linux.IOEventSize), &reserved)
	if err != nil {
		t.Fatal(err)
	}
	other, second, err := mm.NewAIOContext(ctx, 1, &reserved)
	if err != nil {
		t.Fatal(err)
	}
	tail := hostarch.Addr(addr) + hostarch.Addr(first.ring.fr.Length()-pageSize)
	_, err = mm.MRemap(ctx, hostarch.Addr(other), pageSize, pageSize, MRemapOpts{Move: MRemapMustMove, NewAddr: tail})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := mm.LookupAIOContext(ctx, uint64(tail)); err != nil || got != second {
		t.Fatalf("lookup of moved context: got %p, %v", got, err)
	}
	if got := mm.DestroyAIOContext(ctx, addr); got != first {
		t.Fatal("destroyed the wrong context")
	}
	if _, err := mm.LookupAIOContext(ctx, uint64(tail)); !linuxerr.Equals(linuxerr.EINVAL, err) {
		t.Fatalf("lookup after unmapping the recorded range: got %v, want EINVAL", err)
	}
	if got := reserved.Load(); got != 1 {
		t.Fatalf("reserved after destroying the first context = %d, want 1", got)
	}
	mm.AbortAIOContext(ctx, second)
	if got := reserved.Load(); got != 0 {
		t.Fatalf("reserved after rollback of the unmapped context = %d, want 0", got)
	}
}

// Two independent memory managers share the kernel's reservation count.
func TestAIOReservations(t *testing.T) {
	ctx := contexttest.Context(t)
	first := testMemoryManager(ctx, t)
	second := testMemoryManager(ctx, t)
	defer second.DecUsers(ctx)
	reserved := atomicbitops.FromInt32(linux.AIOMaxNr - 2)
	_, _, err := first.NewAIOContext(ctx, 2, &reserved)
	if err != nil {
		first.DecUsers(ctx)
		t.Fatal(err)
	}
	if _, _, err := second.NewAIOContext(ctx, 1, &reserved); !linuxerr.Equals(linuxerr.EAGAIN, err) {
		t.Errorf("setup at capacity: got %v, want EAGAIN", err)
	}
	first.DecUsers(ctx)
	addr, _, err := second.NewAIOContext(ctx, 2, &reserved)
	if err != nil {
		t.Fatalf("setup after first MM exited: %v", err)
	}
	second.DestroyAIOContext(ctx, addr)
	if got := reserved.Load(); got != linux.AIOMaxNr-2 {
		t.Errorf("reserved after destroy = %d, want %d", got, linux.AIOMaxNr-2)
	}
}

// TestAIOLookupAfterDestroy tests that AIOContext should not be able to be
// looked up after memory manager is destroyed.
func TestAIOLookupAfterDestroy(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)

	id, _, err := mm.NewAIOContext(ctx, 1, new(atomicbitops.Int32))
	if err != nil {
		mm.DecUsers(ctx)
		t.Fatalf("mm.NewAIOContext got err %v want nil", err)
	}
	mm.DecUsers(ctx) // This destroys the AIOContext manager.

	if _, err := mm.LookupAIOContext(ctx, id); err == nil {
		t.Errorf("AIOContext found even after AIOContext manager is destroyed")
	}
}

func TestGetAllocationDirection(t *testing.T) {
	testCases := []struct {
		name          string
		mmapDirection arch.MmapDirection
		ar            hostarch.AddrRange
		vma           *vma
		expected      pgalloc.Direction
	}{
		{
			"No last fault in vma with mmap direction BottomUp",
			arch.MmapBottomUp,
			hostarch.AddrRange{123, 456},
			&vma{lastFault: 0},
			pgalloc.BottomUp,
		},
		{
			"No last fault in vma with mmap direction TopDown",
			arch.MmapTopDown,
			hostarch.AddrRange{123, 456},
			&vma{lastFault: 0},
			pgalloc.TopDown,
		},
		{
			"Last fault in vma equals to addr range, with mmap direction BottomUp",
			arch.MmapBottomUp,
			hostarch.AddrRange{123, 456},
			&vma{lastFault: 123},
			pgalloc.BottomUp,
		},
		{
			"Last fault in vma equals to addr range, with mmap direction TopDown",
			arch.MmapTopDown,
			hostarch.AddrRange{123, 456},
			&vma{lastFault: 123},
			pgalloc.TopDown,
		},
		{
			"Last fault in vma greater than addr range",
			arch.MmapTopDown,
			hostarch.AddrRange{123, 456},
			&vma{lastFault: 456},
			pgalloc.TopDown,
		},
		{
			"Last fault in vma smaller than addr range",
			arch.MmapTopDown,
			hostarch.AddrRange{123, 456},
			&vma{lastFault: 100},
			pgalloc.BottomUp,
		},
	}
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			mm := testMemoryManagerWithMmapDirection(ctx, t, test.mmapDirection)
			actual := mm.getAllocationDirection(test.ar, test.vma)
			if actual != test.expected {
				t.Errorf("Unexpected allocation direction. Expected: %s, Actual: %s", test.expected, actual)
			}
		})
	}
}

// readPinnedRange returns the current contents of the pinned range pr.
func readPinnedRange(t *testing.T, pr PinnedRange) []byte {
	t.Helper()
	ims, err := pr.File.MapInternal(pr.FileRange(), hostarch.Read)
	if err != nil {
		t.Fatalf("MapInternal got err %v want nil", err)
	}
	buf := make([]byte, pr.Source.Length())
	if _, err := safemem.CopySeq(safemem.BlockSeqOf(safemem.BlockFromSafeSlice(buf)), ims); err != nil {
		t.Fatalf("CopySeq got err %v want nil", err)
	}
	return buf
}

// TestPinnedPagesCopiedOnFork tests that Fork copies pinned pages to the
// child immediately instead of making them copy-on-write, so that the
// parent's mappings never diverge from pages registered for DMA.
func TestPinnedPagesCopiedOnFork(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	// Map 3 pages, but pin only the middle page, so that Fork must handle
	// both the pinned page and the copy-on-write pages surrounding it.
	const npages = 3
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   npages * pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	preFork := bytes.Repeat([]byte{'A'}, npages*pageSizeInt)
	if _, err := mm.CopyOut(ctx, addr, preFork, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}

	pinAR := hostarch.AddrRange{
		Start: addr + pageSizeAddr,
		End:   addr + 2*pageSizeAddr,
	}
	prs, err := mm.Pin(ctx, pinAR, hostarch.ReadWrite, false /* ignorePermissions */)
	if err != nil {
		t.Fatalf("Pin got err %v want nil", err)
	}
	defer Unpin(prs)

	// Fork twice so that both the first fork of a pinned pma, and the fork
	// of the resulting parent pma state, are tested.
	for i := 0; i < 2; i++ {
		mm2, err := mm.Fork(ctx)
		if err != nil {
			t.Fatalf("Fork got err %v want nil", err)
		}
		defer mm2.DecUsers(ctx)

		// The parent's writes to the pinned page must be visible through the
		// pinned range, i.e. the parent must not have been moved to a new
		// copy of the page by copy-on-write.
		postFork := bytes.Repeat([]byte{'B' + byte(i)}, npages*pageSizeInt)
		if _, err := mm.CopyOut(ctx, addr, postFork, usermem.IOOpts{}); err != nil {
			t.Fatalf("CopyOut got err %v want nil", err)
		}
		if got, want := readPinnedRange(t, prs[0]), postFork[:hostarch.PageSize]; !bytes.Equal(got, want) {
			t.Errorf("pinned page contains %q..., want %q...; parent's mapping of the pinned page diverged", got[:4], want[:4])
		}

		// The child must see the pre-fork contents of all pages.
		childBuf := make([]byte, npages*hostarch.PageSize)
		if _, err := mm2.CopyIn(ctx, addr, childBuf, usermem.IOOpts{}); err != nil {
			t.Fatalf("CopyIn got err %v want nil", err)
		}
		if !bytes.Equal(childBuf, preFork) {
			t.Errorf("child read %q..., want %q...", childBuf[:4], preFork[:4])
		}

		// The child's writes must not be visible through the pinned range.
		if _, err := mm2.CopyOut(ctx, addr, bytes.Repeat([]byte{'z'}, npages*pageSizeInt), usermem.IOOpts{}); err != nil {
			t.Fatalf("CopyOut got err %v want nil", err)
		}
		if got, want := readPinnedRange(t, prs[0]), postFork[:hostarch.PageSize]; !bytes.Equal(got, want) {
			t.Errorf("pinned page contains %q..., want %q...; child's writes are visible through the pinned range", got[:4], want[:4])
		}

		preFork = postFork
	}
}

// TestPinUnsharesCopyOnWritePages tests that pinning copy-on-write pages
// breaks copy-on-write, so that the pinned pages are those mapped by the
// pinning process, even if the pin does not require write access.
func TestPinUnsharesCopyOnWritePages(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	preFork := bytes.Repeat([]byte{'A'}, pageSizeInt)
	if _, err := mm.CopyOut(ctx, addr, preFork, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}

	// Make the page copy-on-write by forking, then pin it for reading only.
	mm2, err := mm.Fork(ctx)
	if err != nil {
		t.Fatalf("Fork got err %v want nil", err)
	}
	defer mm2.DecUsers(ctx)
	ar := hostarch.AddrRange{
		Start: addr,
		End:   addr + pageSizeAddr,
	}
	prs, err := mm.Pin(ctx, ar, hostarch.Read, false /* ignorePermissions */)
	if err != nil {
		t.Fatalf("Pin got err %v want nil", err)
	}
	defer Unpin(prs)

	// The parent's writes must be visible through the pinned range, and must
	// not be visible to the child.
	postFork := bytes.Repeat([]byte{'B'}, pageSizeInt)
	if _, err := mm.CopyOut(ctx, addr, postFork, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}
	if got := readPinnedRange(t, prs[0]); !bytes.Equal(got, postFork) {
		t.Errorf("pinned page contains %q..., want %q...; pin did not unshare the copy-on-write page", got[:4], postFork[:4])
	}
	childBuf := make([]byte, hostarch.PageSize)
	if _, err := mm2.CopyIn(ctx, addr, childBuf, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyIn got err %v want nil", err)
	}
	if !bytes.Equal(childBuf, preFork) {
		t.Errorf("child read %q..., want %q...", childBuf[:4], preFork[:4])
	}
}

// TestUnpinnedPagesCopyOnWriteAfterFork tests that pages that were pinned but
// have been unpinned are once again made copy-on-write by Fork.
func TestUnpinnedPagesCopyOnWriteAfterFork(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	if _, err := mm.CopyOut(ctx, addr, bytes.Repeat([]byte{'A'}, pageSizeInt), usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}

	ar := hostarch.AddrRange{
		Start: addr,
		End:   addr + pageSizeAddr,
	}
	prs, err := mm.Pin(ctx, ar, hostarch.ReadWrite, false /* ignorePermissions */)
	if err != nil {
		t.Fatalf("Pin got err %v want nil", err)
	}
	Unpin(prs)

	mm2, err := mm.Fork(ctx)
	if err != nil {
		t.Fatalf("Fork got err %v want nil", err)
	}
	defer mm2.DecUsers(ctx)

	// Since no pages remain pinned, all pages should be copy-on-write, not
	// copied for the child.
	mm.activeMu.RLock()
	pseg := mm.pmas.FindSegment(addr)
	if !pseg.Ok() {
		mm.activeMu.RUnlock()
		t.Fatalf("no pma for addr %#x", addr)
	}
	needCOW := pseg.ValuePtr().needCOW
	mm.activeMu.RUnlock()
	if !needCOW {
		t.Errorf("pma is not copy-on-write after fork of unpinned page")
	}
}

func TestMRemapMappableOffsetOverflow(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	mf := pgalloc.MemoryFileFromContext(ctx)
	fr, err := mf.Allocate(3*pageSize, pgalloc.AllocOpts{})
	if err != nil {
		t.Fatalf("failed to allocate memory file range: %v", err)
	}
	mappable := NewSpecialMappable("test_mappable", mf, fr)
	defer mappable.DecRef(ctx)

	// Map a page at a high offset (2^64 - 2*PageSize).
	// This mapping itself is valid because offset + length (2^64 - PageSize) does not overflow.
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:          pageSize,
		MappingIdentity: mappable,
		Mappable:        mappable,
		Offset:          ^uint64(0) - 2*pageSize + 1,
		Private:         true,
		MaxPerms:        hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}

	// 1. A shrink should succeed, even if offset+newSize overflows.
	// We remap with oldSize = 3*PageSize, newSize = 2*PageSize.
	if _, err := mm.MRemap(ctx, addr, 3*pageSize, 2*pageSize, MRemapOpts{}); err != nil {
		t.Errorf("MRemap shrink got err %v want nil", err)
	}

	// 2. A grow should fail if offset+newSize overflows.
	// We remap with oldSize = PageSize, newSize = 3*PageSize.
	if _, err := mm.MRemap(ctx, addr, pageSize, 3*pageSize, MRemapOpts{}); !linuxerr.Equals(linuxerr.EINVAL, err) {
		t.Errorf("MRemap grow got err %v want EINVAL", err)
	}
}

// pmaAt returns the offset into the backing file for the page at addr that is in mm,
// and whether the pma mapping is COW.
func pmaAt(t *testing.T, mm *MemoryManager, addr hostarch.Addr) (uint64, bool) {
	t.Helper()
	mm.activeMu.RLock()
	defer mm.activeMu.RUnlock()
	pseg := mm.pmas.FindSegment(addr)
	if !pseg.Ok() {
		t.Fatalf("no pma for addr %#x", addr)
	}
	fr := pseg.fileRangeOf(hostarch.AddrRange{
		Start: addr,
		End:   addr + pageSizeAddr,
	})
	return fr.Start, pseg.ValuePtr().needCOW
}

// TestForkSkipsDontForkMappings tests that Fork does not give the child
// MADV_DONTFORK mappings or the pages in them, and does not mark those pages
// as COW in the parent.
func TestForkSkipsDontForkMappings(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	// Populate both pages before applying MADV_DONTFORK to only the second, so
	// that Fork must split a pma so it can skip the MADV_DONTFORK mapping.
	const npages = 2
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   npages * pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	preFork := bytes.Repeat([]byte{'A'}, npages*pageSizeInt)
	if _, err := mm.CopyOut(ctx, addr, preFork, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}
	dontForkAddr := addr + pageSizeAddr
	if err := mm.SetDontFork(dontForkAddr, pageSize, true); err != nil {
		t.Fatalf("SetDontFork got err %v want nil", err)
	}

	mm2, err := mm.Fork(ctx)
	if err != nil {
		t.Fatalf("Fork got err %v want nil", err)
	}
	defer mm2.DecUsers(ctx)

	// The child must see the pre-fork contents of the first page, and must not
	// have the second page mapped.
	buf := make([]byte, hostarch.PageSize)
	if _, err := mm2.CopyIn(ctx, addr, buf, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyIn got err %v want nil", err)
	}
	if !bytes.Equal(buf, preFork[:hostarch.PageSize]) {
		t.Errorf("child read %q..., want %q...", buf[:4], preFork[:4])
	}
	if _, err := mm2.CopyIn(ctx, dontForkAddr, buf, usermem.IOOpts{}); !linuxerr.Equals(linuxerr.EFAULT, err) {
		t.Errorf("CopyIn of MADV_DONTFORK page got err %v want EFAULT", err)
	}

	if _, needCOW := pmaAt(t, mm, dontForkAddr); needCOW {
		t.Errorf("parent's MADV_DONTFORK pma is copy-on-write after fork")
	}
}

// TestForkSkipsMMapOptsDontFork tests that Fork does not give the child
// mappings created with MMapOpts.DontFork.
func TestForkSkipsMMapOptsDontFork(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
		DontFork: true,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	buf := make([]byte, hostarch.PageSize)
	if _, err := mm.CopyOut(ctx, addr, buf, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}

	mm2, err := mm.Fork(ctx)
	if err != nil {
		t.Fatalf("Fork got err %v want nil", err)
	}
	defer mm2.DecUsers(ctx)

	if _, err := mm2.CopyIn(ctx, addr, buf, usermem.IOOpts{}); !linuxerr.Equals(linuxerr.EFAULT, err) {
		t.Errorf("child CopyIn of DontFork mapping got err %v want EFAULT", err)
	}
	if _, err := mm.CopyIn(ctx, addr, buf, usermem.IOOpts{}); err != nil {
		t.Errorf("parent CopyIn of DontFork mapping got err %v want nil", err)
	}
}

// testMemoryManagerWithExhaustibleMemory returns a MemoryManager whose memory
// file is backed by a new memfd, and a function that exhausts the memory file
// by sealing the memfd against growth and allocating all of its free pages,
// causing later allocations from it to fail. Since the memory file releases
// freed pages asynchronously, pages freed before calling exhaust may become
// allocatable after it returns, so callers must not free memory from the
// memory file before calling exhaust.
func testMemoryManagerWithExhaustibleMemory(ctx context.Context, t *testing.T) (*MemoryManager, func()) {
	const name = "mm-test-memory"
	memfd, err := memutil.CreateMemFD(name, unix.MFD_ALLOW_SEALING)
	if err != nil {
		t.Fatalf("CreateMemFD got err %v want nil", err)
	}
	memfile := os.NewFile(uintptr(memfd), name)
	mf, err := pgalloc.NewMemoryFile(memfile, pgalloc.MemoryFileOpts{
		DisableMemoryAccounting: true,
	})
	if err != nil {
		memfile.Close()
		t.Fatalf("NewMemoryFile got err %v want nil", err)
	}
	mm := testMemoryManager(ctx, t)
	mm.mf = mf // mm has no mappings yet.

	exhaust := func() {
		t.Helper()
		if _, err := unix.FcntlInt(uintptr(memfd), unix.F_ADD_SEALS, unix.F_SEAL_GROW); err != nil {
			t.Fatalf("fcntl(F_ADD_SEALS, F_SEAL_GROW) got err %v want nil", err)
		}
		var frs []memmap.FileRange
		t.Cleanup(func() {
			for _, fr := range frs {
				mf.DecRef(fr)
			}
		})
		// Since mf can no longer grow, this terminates once all of its free
		// pages are allocated. The allocated pages are never committed.
		for length := uint64(1 << 30); length >= pageSize; length /= 2 {
			for {
				fr, err := mf.Allocate(length, pgalloc.AllocOpts{})
				if err != nil {
					break
				}
				frs = append(frs, fr)
			}
		}
	}
	return mm, exhaust
}

// TestForkCopyFailure tests that if Fork fails to copy pages for the child, it
// releases the references that it took for the child, leaving the parent's
// memory unchanged and usable.
func TestForkCopyFailure(t *testing.T) {
	for _, test := range []struct {
		name string
		// eagerForkCopy is memmap.MMapOpts.EagerForkCopy for the second page.
		eagerForkCopy bool
		// If pin is true, the second page is pinned.
		pin bool
	}{
		{
			name:          "EagerForkCopy",
			eagerForkCopy: true,
		},
		{
			name: "Pinned",
			pin:  true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			// Used to exhaust memory later.
			mm, exhaustMemory := testMemoryManagerWithExhaustibleMemory(ctx, t)
			defer mm.DecUsers(ctx)

			// Map a page that Fork marks COW, followed by a page that
			// Fork must copy, so that Fork fails after taking a reference on
			// the first page for the child. Map the pages separately, rather
			// than replacing part of a larger mapping, since MMap populates
			// small anonymous mappings, and replacing part of one would free
			// memory before exhaustMemory.
			const npages = 2
			opts := memmap.MMapOpts{
				Length:   pageSize,
				Private:  true,
				Perms:    hostarch.ReadWrite,
				MaxPerms: hostarch.AnyAccess,
			}
			addr, err := mm.MMap(ctx, opts)
			if err != nil {
				t.Fatalf("MMap got err %v want nil", err)
			}
			copyAR := hostarch.AddrRange{
				Start: addr + pageSizeAddr,
				End:   addr + npages*pageSizeAddr,
			}
			opts.Addr = copyAR.Start
			opts.Fixed = true
			opts.EagerForkCopy = test.eagerForkCopy
			if _, err := mm.MMap(ctx, opts); err != nil {
				t.Fatalf("MMap got err %v want nil", err)
			}
			if test.pin {
				prs, err := mm.Pin(ctx, copyAR, hostarch.ReadWrite, false /* ignorePermissions */)
				if err != nil {
					t.Fatalf("Pin got err %v want nil", err)
				}
				t.Cleanup(func() { Unpin(prs) })
			}
			preFork := bytes.Repeat([]byte{'A'}, npages*pageSizeInt)
			if _, err := mm.CopyOut(ctx, addr, preFork, usermem.IOOpts{}); err != nil {
				t.Fatalf("CopyOut got err %v want nil", err)
			}

			// Also map a MappingIdentity, on which Fork takes a reference for
			// the child.
			mf := pgalloc.MemoryFileFromContext(ctx)
			fr, err := mf.Allocate(pageSize, pgalloc.AllocOpts{})
			if err != nil {
				t.Fatalf("Allocate got err %v want nil", err)
			}
			mappable := NewSpecialMappable("test_mappable", mf, fr)
			defer mappable.DecRef(ctx)
			if _, err := mm.MMap(ctx, memmap.MMapOpts{
				Length:          pageSize,
				MappingIdentity: mappable,
				Mappable:        mappable,
				Private:         true,
				MaxPerms:        hostarch.AnyAccess,
			}); err != nil {
				t.Fatalf("MMap got err %v want nil", err)
			}
			wantRefs := mappable.ReadRefs()

			// Prevent Fork from allocating memory to copy pages for the child.
			exhaustMemory()
			if mm2, err := mm.Fork(ctx); err == nil {
				mm2.DecUsers(ctx)
				t.Fatalf("Fork got err nil want non-nil")
			}

			if got := mappable.ReadRefs(); got != wantRefs {
				t.Errorf("MappingIdentity has %d references after failed fork, want %d", got, wantRefs)
			}
			off, _ := pmaAt(t, mm, addr)
			if !mm.mf.HasUniqueRef(memmap.FileRange{Start: off, End: off + pageSize}) {
				t.Errorf("parent's copy-on-write page is still shared after failed fork")
			}

			// The parent's memory must be unchanged, and since the parent no
			// longer shares its pages with the child, writing to them must not
			// require allocating memory.
			buf := make([]byte, npages*hostarch.PageSize)
			if _, err := mm.CopyIn(ctx, addr, buf, usermem.IOOpts{}); err != nil {
				t.Fatalf("CopyIn got err %v want nil", err)
			}
			if !bytes.Equal(buf, preFork) {
				t.Errorf("parent read %q..., want %q...", buf[:4], preFork[:4])
			}
			if _, err := mm.CopyOut(ctx, addr, buf, usermem.IOOpts{}); err != nil {
				t.Errorf("CopyOut got err %v want nil", err)
			}
		})
	}
}

// TestEagerForkCopy tests that Fork gives the child a copy of pages in
// EagerForkCopy mappings immediately, so that later writes by the parent do
// not break COW, replacing the pages mapped by the parent.
func TestEagerForkCopy(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	// Mirror the usertrap table: read/execute for the application, but
	// written by the sentry with IgnorePermissions.
	const npages = 2
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:        npages * pageSize,
		Private:       true,
		Perms:         hostarch.ReadExecute,
		MaxPerms:      hostarch.AnyAccess,
		EagerForkCopy: true,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	ignorePerms := usermem.IOOpts{IgnorePermissions: true}
	preFork := bytes.Repeat([]byte{'A'}, npages*pageSizeInt)
	if _, err := mm.CopyOut(ctx, addr, preFork, ignorePerms); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}

	offBefore, _ := pmaAt(t, mm, addr)

	// Fork twice to check that the parent's pma remains eligible for eager
	// copying after the first fork.
	for i := 0; i < 2; i++ {
		mm2, err := mm.Fork(ctx)
		if err != nil {
			t.Fatalf("Fork got err %v want nil", err)
		}
		defer mm2.DecUsers(ctx)

		if _, needCOW := pmaAt(t, mm, addr); needCOW {
			t.Errorf("parent pma is copy-on-write after fork")
		}
		childOff, childNeedCOW := pmaAt(t, mm2, addr)
		if childNeedCOW {
			t.Errorf("child pma is copy-on-write after fork")
		}
		if childOff == offBefore {
			t.Errorf("child pma shares memory with the parent at offset %#x", childOff)
		}

		// The parent's writes must not break COW.
		postFork := bytes.Repeat([]byte{'B' + byte(i)}, npages*pageSizeInt)
		if _, err := mm.CopyOut(ctx, addr, postFork, ignorePerms); err != nil {
			t.Fatalf("CopyOut got err %v want nil", err)
		}
		if off, _ := pmaAt(t, mm, addr); off != offBefore {
			t.Errorf("parent pma moved from offset %#x to %#x after write", offBefore, off)
		}

		// The child's view must be unchanged.
		childBuf := make([]byte, npages*hostarch.PageSize)
		if _, err := mm2.CopyIn(ctx, addr, childBuf, usermem.IOOpts{}); err != nil {
			t.Fatalf("CopyIn got err %v want nil", err)
		}
		if !bytes.Equal(childBuf, preFork) {
			t.Errorf("child read %q..., want %q...", childBuf[:4], preFork[:4])
		}
		preFork = postFork
	}
}

// TestEagerForkCopyAdjacentMappings tests that Fork only copies pages in
// EagerForkCopy mappings for the child, and still makes pages in adjacent
// mappings marked COW.
func TestEagerForkCopyAdjacentMappings(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	// Map an EagerForkCopy mapping between two mappings with otherwise
	// identical options, so that only EagerForkCopy distinguishes them.
	const npages = 4
	opts := memmap.MMapOpts{
		Length:   npages * pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	}
	addr, err := mm.MMap(ctx, opts)
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	eagerAR := hostarch.AddrRange{
		Start: addr + pageSizeAddr,
		End:   addr + (npages-1)*pageSizeAddr,
	}
	opts.Length = uint64(eagerAR.Length())
	opts.Addr = eagerAR.Start
	opts.Fixed = true
	opts.Unmap = true
	opts.EagerForkCopy = true
	if _, err := mm.MMap(ctx, opts); err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	preFork := bytes.Repeat([]byte{'A'}, npages*pageSizeInt)
	if _, err := mm.CopyOut(ctx, addr, preFork, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}

	mm2, err := mm.Fork(ctx)
	if err != nil {
		t.Fatalf("Fork got err %v want nil", err)
	}
	defer mm2.DecUsers(ctx)

	// Only the parent's pages outside of the EagerForkCopy mapping should
	// have been made copy-on-write.
	for i := 0; i < npages; i++ {
		pageAddr := addr + hostarch.Addr(i)*pageSizeAddr
		wantCOW := !eagerAR.Contains(pageAddr)
		if _, needCOW := pmaAt(t, mm, pageAddr); needCOW != wantCOW {
			t.Errorf("parent pma for page %d: got needCOW %t want %t", i, needCOW, wantCOW)
		}
	}

	// The child must see the pre-fork contents of all pages, and not the
	// parent's post-fork writes.
	postFork := bytes.Repeat([]byte{'B'}, npages*pageSizeInt)
	if _, err := mm.CopyOut(ctx, addr, postFork, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}
	childBuf := make([]byte, npages*hostarch.PageSize)
	if _, err := mm2.CopyIn(ctx, addr, childBuf, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyIn got err %v want nil", err)
	}
	if !bytes.Equal(childBuf, preFork) {
		t.Errorf("child read %q..., want %q...", childBuf[:4], preFork[:4])
	}
}

// wantError reports a test error if err is not want. op describes the
// operation that returned err.
func wantError(t *testing.T, want *errors.Error, op string, err error) {
	t.Helper()
	if !linuxerr.Equals(want, err) {
		t.Errorf("%s got err %v want %v", op, err, want)
	}
}

// TestSealedMapping tests that application operations that would
// modify a sealed vma fail with EPERM, without modifying other vmas in the
// same range.
func TestSealedMapping(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	// Map three unsealed pages, then replace the middle page with a sealed
	// mapping.
	base, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   3 * pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	sealedAddr := base + pageSizeAddr
	if _, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Addr:     sealedAddr,
		Fixed:    true,
		Unmap:    true,
		Private:  true,
		Perms:    hostarch.ReadExecute,
		MaxPerms: hostarch.AnyAccess,
		Sealed:   true,
	}); err != nil {
		t.Fatalf("MMap(Sealed) got err %v want nil", err)
	}
	all := 3 * pageSize

	wantError(t, linuxerr.EPERM, "MUnmap(sealed)", mm.MUnmap(ctx, sealedAddr, pageSize))
	wantError(t, linuxerr.EPERM, "MUnmap(all)", mm.MUnmap(ctx, base, all))
	wantError(t, linuxerr.EPERM, "MProtect(sealed)", mm.MProtect(sealedAddr, pageSize, hostarch.ReadWrite, false))
	wantError(t, linuxerr.EPERM, "MProtect(all)", mm.MProtect(base, all, hostarch.Read, false))
	wantError(t, linuxerr.EPERM, "Decommit(sealed)", mm.Decommit(sealedAddr, pageSize))
	wantError(t, linuxerr.EPERM, "SetDontFork(all)", mm.SetDontFork(base, all, true))
	_, err = mm.MRemap(ctx, sealedAddr, pageSize, 2*pageSize, MRemapOpts{Move: MRemapMayMove})
	wantError(t, linuxerr.EPERM, "MRemap(grow sealed)", err)
	_, err = mm.MRemap(ctx, sealedAddr, 0, pageSize, MRemapOpts{Move: MRemapMayMove})
	wantError(t, linuxerr.EPERM, "MRemap(copy sealed)", err)
	_, err = mm.MRemap(ctx, base, pageSize, pageSize, MRemapOpts{Move: MRemapMustMove, NewAddr: sealedAddr})
	wantError(t, linuxerr.EPERM, "MRemap(move onto sealed)", err)
	_, err = mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Addr:     sealedAddr,
		Fixed:    true,
		Unmap:    true,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	wantError(t, linuxerr.EPERM, "MMap(MAP_FIXED over sealed)", err)

	// None of the above should have modified the unsealed neighbors.
	b := []byte{'x'}
	for _, addr := range []hostarch.Addr{base, base + 2*pageSizeAddr} {
		if _, err := mm.CopyOut(ctx, addr, b, usermem.IOOpts{}); err != nil {
			t.Errorf("CopyOut(%#x) got err %v want nil", addr, err)
		}
	}
	mm.mappingMu.RLock()
	dontfork := mm.vmas.FindSegment(base).ValuePtr().dontfork
	mm.mappingMu.RUnlock()
	if dontfork {
		t.Errorf("unsealed vma became MADV_DONTFORK after failed SetDontFork")
	}

	// madvise operations are refused on sealed vmas, even ones that
	// would be no-ops.
	wantError(t, linuxerr.EPERM, "SetDontFork(sealed, false)", mm.SetDontFork(sealedAddr, pageSize, false))
	wantError(t, linuxerr.EPERM, "SetVMAAnonName(sealed)", mm.SetVMAAnonName(sealedAddr, pageSize, "x", false))

	// Operations that don't touch the sealed vma still work.
	if err := mm.MUnmap(ctx, base, pageSize); err != nil {
		t.Errorf("MUnmap(unsealed neighbor) got err %v want nil", err)
	}

	// Seals are inherited across fork.
	mm2, err := mm.Fork(ctx)
	if err != nil {
		t.Fatalf("Fork got err %v want nil", err)
	}
	defer mm2.DecUsers(ctx)
	wantError(t, linuxerr.EPERM, "child MUnmap(sealed)", mm2.MUnmap(ctx, sealedAddr, pageSize))
}

// gatedReaderAt blocks reads past offset from until `gate` is closed.
type gatedReaderAt struct {
	io.ReaderAt
	from int64
	gate chan struct{}
}

// ReadAt implements `io.ReaderAt.ReadAt`.
func (g *gatedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > g.from {
		<-g.gate
	}
	return g.ReaderAt.ReadAt(p, off)
}

func newTestMemoryFile(t *testing.T) *pgalloc.MemoryFile {
	memfd, err := memutil.CreateMemFD("mm-test-memory", 0)
	if err != nil {
		t.Fatalf("CreateMemFD: got err %v, want nil", err)
	}
	memfile := os.NewFile(uintptr(memfd), "mm-test-memory")
	mf, err := pgalloc.NewMemoryFile(memfile, pgalloc.MemoryFileOpts{
		DisableMemoryAccounting: true,
	})
	if err != nil {
		memfile.Close()
		t.Fatalf("NewMemoryFile: got err %v, want nil", err)
	}
	t.Cleanup(mf.Destroy)
	return mf
}

// TestIODuringAsyncPageLoad tests that I/O to part of a pma whose pages are
// being loaded asynchronously does not wait for the rest of the pma to load.
func TestIODuringAsyncPageLoad(t *testing.T) {
	const (
		size  = 2 * (32 << 20)
		gated = (32 << 20)
	)
	ctx := contexttest.Context(t)

	src := newTestMemoryFile(t)
	fr, err := src.Allocate(size, pgalloc.AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatalf("Allocate got err %v want nil", err)
	}
	if _, err := unix.Pwrite(src.FD(), bytes.Repeat([]byte{1}, size), int64(fr.Start)); err != nil {
		t.Fatalf("Pwrite got err %v want nil", err)
	}
	var metadata, pages bytes.Buffer
	saveDone := make(chan error, 1)
	apfs, err := pgalloc.StartAsyncPagesFileSave(stateio.NewIOWriter(&pages, 1<<20, 1, 1), func(err error) { saveDone <- err })
	if err != nil {
		t.Fatalf("StartAsyncPagesFileSave got err %v want nil", err)
	}
	if err := src.SaveTo(ctx, &metadata, &pgalloc.SaveOpts{PagesFile: apfs}); err != nil {
		t.Fatalf("SaveTo got err %v want nil", err)
	}
	apfs.MemoryFilesDone()
	if err := <-saveDone; err != nil {
		t.Fatalf("async page save got err %v want nil", err)
	}

	mf := newTestMemoryFile(t)
	gate := make(chan struct{})
	loadDone := make(chan error, 1)
	apfl, err := pgalloc.StartAsyncPagesFileLoad(stateio.NewIOReader(&gatedReaderAt{bytes.NewReader(pages.Bytes()), gated, gate}, 1<<20, 1, 2), func(err error) { loadDone <- err }, nil, pgalloc.AsyncPagesFileLoadOpts{})
	if err != nil {
		t.Fatalf("StartAsyncPagesFileLoad got err %v want nil", err)
	}
	if err := mf.LoadFrom(ctx, &metadata, &pgalloc.LoadOpts{PagesFile: apfl}); err != nil {
		t.Fatalf("LoadFrom got err %v want nil", err)
	}
	apfl.MemoryFilesDone()

	// Map the restored pages with a single pma.
	mm := testMemoryManager(ctx, t)
	mm.mf = mf // mm has no mappings yet.
	defer mm.DecUsers(ctx)
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   size,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	ar := hostarch.AddrRange{addr, addr + size}
	mm.activeMu.Lock()
	mm.pmas.Insert(mm.pmas.FindGap(ar.Start), ar, pma{
		file:           mf,
		off:            fr.Start,
		translatePerms: hostarch.AnyAccess,
		effectivePerms: hostarch.ReadWrite,
		maxPerms:       hostarch.AnyAccess,
		private:        true,
	})
	mm.addRSSLocked(ar)
	mm.activeMu.Unlock()

	// I/O to pages past offset gated waits until gate is closed, but should
	// not block concurrent I/O to other pages.
	gatedErr := make(chan error, 1)
	go func() {
		_, err := mm.CopyIn(ctx, addr+gated+pageSizeAddr, make([]byte, 8), usermem.IOOpts{})
		gatedErr <- err
	}()
	timer := time.AfterFunc(10*time.Second, func() {
		t.Errorf("CopyIn waited for pages past offset %#x", gated)
		close(gate)
	})
	b := make([]byte, 8)
	for end := time.Now().Add(100 * time.Millisecond); time.Now().Before(end); {
		if _, err = mm.CopyIn(ctx, addr+pageSizeAddr, b, usermem.IOOpts{}); err != nil {
			break
		}
	}
	if timer.Stop() {
		close(gate)
	}
	if err := <-gatedErr; err != nil {
		t.Errorf("CopyIn past offset %#x got err %v want nil", gated, err)
	}
	if err := <-loadDone; err != nil {
		t.Errorf("async page load got err %v want nil", err)
	}
	if err != nil {
		t.Fatalf("CopyIn got err %v want nil", err)
	}
	if want := bytes.Repeat([]byte{1}, len(b)); !bytes.Equal(b, want) {
		t.Errorf("CopyIn got %v want %v", b, want)
	}
}

type bufferedIOFallbackFile struct {
	*pgalloc.MemoryFile
}

func (f *bufferedIOFallbackFile) MapInternal(fr memmap.FileRange, at hostarch.AccessType) (safemem.BlockSeq, error) {
	return safemem.BlockSeq{}, memmap.BufferedIOFallbackErr{}
}

func (f *bufferedIOFallbackFile) BufferReadAt(off uint64, dst []byte) (uint64, error) {
	ims, err := f.MemoryFile.MapInternal(memmap.FileRange{Start: off, End: off + uint64(len(dst))}, hostarch.Read)
	if err != nil {
		return 0, err
	}
	return safemem.CopySeq(safemem.BlockSeqOf(safemem.BlockFromSafeSlice(dst)), ims)
}

func (f *bufferedIOFallbackFile) BufferWriteAt(off uint64, src []byte) (uint64, error) {
	ims, err := f.MemoryFile.MapInternal(memmap.FileRange{Start: off, End: off + uint64(len(src))}, hostarch.Write)
	if err != nil {
		return 0, err
	}
	return safemem.CopySeq(ims, safemem.BlockSeqOf(safemem.BlockFromSafeSlice(src)))
}

type bufferedIOFallbackMappable struct {
	*SpecialMappable
	file memmap.File
}

func (m *bufferedIOFallbackMappable) Translate(ctx context.Context, required, optional memmap.MappableRange, at hostarch.AccessType) ([]memmap.Translation, error) {
	ts, err := m.SpecialMappable.Translate(ctx, required, optional, at)
	for i := range ts {
		ts[i].File = m.file
	}
	return ts, err
}

// TestEnsurePMAsExistBufferedIOFallback tests that EnsurePMAsExist doesn't
// modify the contents of a mapping whose memmap.File requires buffered I/O.
func TestEnsurePMAsExistBufferedIOFallback(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	mf := pgalloc.MemoryFileFromContext(ctx)
	fr, err := mf.Allocate(pageSize, pgalloc.AllocOpts{})
	if err != nil {
		t.Fatalf("failed to allocate memory file range: %v", err)
	}
	want := bytes.Repeat([]byte{0xa5}, pageSizeInt)
	ims, err := mf.MapInternal(fr, hostarch.Write)
	if err != nil {
		t.Fatalf("MapInternal got err %v want nil", err)
	}
	if _, err := safemem.CopySeq(ims, safemem.BlockSeqOf(safemem.BlockFromSafeSlice(want))); err != nil {
		t.Fatalf("failed to fill memory file range: %v", err)
	}

	mappable := &bufferedIOFallbackMappable{
		SpecialMappable: NewSpecialMappable("buffered_fallback", mf, fr),
		file:            &bufferedIOFallbackFile{MemoryFile: mf},
	}
	defer mappable.DecRef(ctx)

	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:          pageSize,
		MappingIdentity: mappable,
		Mappable:        mappable,
		Private:         false,
		Perms:           hostarch.ReadWrite,
		MaxPerms:        hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}

	n, err := mm.EnsurePMAsExist(ctx, addr, int64(pageSize), usermem.IOOpts{})
	if err != nil || n != int64(pageSize) {
		t.Fatalf("EnsurePMAsExist(%d) got (%d, %v), want (%d, nil)", pageSize, n, err, pageSize)
	}

	got := make([]byte, pageSizeInt)
	ims, err = mf.MapInternal(fr, hostarch.Read)
	if err != nil {
		t.Fatalf("MapInternal got err %v want nil", err)
	}
	if _, err := safemem.CopySeq(safemem.BlockSeqOf(safemem.BlockFromSafeSlice(got)), ims); err != nil {
		t.Fatalf("failed to read memory file range: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("EnsurePMAsExist modified mapped file contents: got %#x..., want %#x...", got[:4], want[:4])
	}
}

// TestGetByteSlicePtrZeroed tests that getByteSlicePtr returns zero-filled
// slices, including when it recycles a slice passed to putByteSlicePtr.
//
// sync.Pool doesn't guarantee that Get returns a slice that was just Put (for
// example, it randomly drops items when the race detector is enabled), so this
// test may not exercise recycling on every iteration. It never fails spuriously.
func TestGetByteSlicePtrZeroed(t *testing.T) {
	for i := 0; i < 100; i++ {
		dirty := getByteSlicePtr(pageSizeInt)
		for j := range *dirty {
			(*dirty)[j] = 0xfe
		}
		putByteSlicePtr(dirty)

		s := getByteSlicePtr(pageSizeInt)
		for j, b := range *s {
			if b != 0 {
				putByteSlicePtr(s)
				t.Fatalf("getByteSlicePtr returned non-zero byte %#x at index %d", b, j)
			}
		}
		putByteSlicePtr(s)
	}
}

// checkPMAPerms checks that no pma allows more than the vmas that it is for.
func checkPMAPerms(t *testing.T, mm *MemoryManager) {
	t.Helper()
	mm.mappingMu.RLock()
	defer mm.mappingMu.RUnlock()
	mm.activeMu.RLock()
	defer mm.activeMu.RUnlock()
	for vseg := mm.vmas.FirstSegment(); vseg.Ok(); vseg = vseg.NextSegment() {
		for pseg := mm.pmas.LowerBoundSegment(vseg.Start()); pseg.Ok() && pseg.Start() < vseg.End(); pseg = pseg.NextSegment() {
			if got, limit := pseg.ValuePtr().effectivePerms, vseg.ValuePtr().effectivePerms; !limit.SupersetOf(got) {
				t.Errorf("pma %v allows %v in vma %v that allows %v", pseg.Range(), got, vseg.Range(), limit)
			}
		}
	}
}

// layerAddressSpace is a platform.AddressSpace that records which pages are
// mapped from files other than mf.
type layerAddressSpace struct {
	platform.AddressSpace
	mf     memmap.File
	layers map[hostarch.Addr]struct{}
}

func (as *layerAddressSpace) MapFile(addr hostarch.Addr, f memmap.File, fr memmap.FileRange, at hostarch.AccessType, precommit bool) error {
	as.Unmap(addr, fr.Length())
	if f != as.mf {
		for off := uint64(0); off < fr.Length(); off += pageSize {
			as.layers[addr+hostarch.Addr(off)] = struct{}{}
		}
	}
	return nil
}

func (as *layerAddressSpace) Unmap(addr hostarch.Addr, length uint64) {
	for page := range as.layers {
		if page >= addr && uint64(page-addr) < length {
			delete(as.layers, page)
		}
	}
}

func (as *layerAddressSpace) Release() {}

type testSharedSource struct{ *SpecialMappable }

func (*testSharedSource) SupportsSharedViews() bool { return true }

type testSharedAS struct {
	*layerAddressSpace
	onRevoke  func()
	failUnmap bool
}

func (as *testSharedAS) MapCheckpointView(addr hostarch.Addr, file memmap.File, fr memmap.FileRange) error {
	return as.MapFile(addr, file, fr, hostarch.Read, false)
}

func (as *testSharedAS) TryUnmap(ar hostarch.AddrRange) bool {
	if as.failUnmap {
		return false
	}
	if fn := as.onRevoke; fn != nil {
		as.onRevoke = nil
		fn()
	}
	as.Unmap(ar.Start, uint64(ar.Length()))
	return true
}

// refusingSharedAS records the attempted checkpoint view and the local
// mapping that replaces it.
type refusingSharedAS struct {
	*testSharedAS
	attempt, local hostarch.AddrRange
}

func (as *refusingSharedAS) MapCheckpointView(addr hostarch.Addr, _ memmap.File, fr memmap.FileRange) error {
	as.attempt = addr.MustToRange(fr.Length())
	return linuxerr.ENOMEM
}

func (as *refusingSharedAS) MapFile(addr hostarch.Addr, file memmap.File, fr memmap.FileRange, _ hostarch.AccessType, _ bool) error {
	if file != as.mf {
		return linuxerr.EIO
	}
	as.local = addr.MustToRange(fr.Length())
	_, err := file.DataFD(fr)
	return err
}

// TestUnloadedPages tests that application mappings of a checkpoint instead of
// pages that were not loaded from it are removed when the pages change.
func TestUnloadedPages(t *testing.T) {
	huge := hostarch.Addr(hostarch.HugePageSize)
	if huge > 32<<20 {
		t.Skip("two huge pages would exceed the test memory budget")
	}
	size := uint64(2 * huge)
	readOnly := 1<<20 + 5*pageSizeAddr // offset of a read-only mapping
	ctx := contexttest.Context(t)
	if platform.FromContext(ctx).MapUnit() != 0 {
		t.Skip("platform doesn't map checkpoints")
	}

	src := newTestMemoryFile(t)
	fr, err := src.Allocate(size, pgalloc.AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatalf("Allocate got err %v want nil", err)
	}
	defer src.DecRef(fr)
	if _, err := unix.Pwrite(src.FD(), bytes.Repeat([]byte{1}, int(size)), int64(fr.Start)); err != nil {
		t.Fatalf("Pwrite got err %v want nil", err)
	}
	name := filepath.Join(t.TempDir(), "pages.img")
	open := func() int32 {
		fd, err := unix.Open(name, unix.O_CREAT|unix.O_RDWR, 0644)
		if err != nil {
			t.Fatalf("Open got err %v want nil", err)
		}
		return int32(fd)
	}
	var metadata bytes.Buffer
	saveDone := make(chan error, 1)
	apfs, err := pgalloc.StartAsyncPagesFileSave(stateio.NewPagesFileFDWriterDefault(open()), func(err error) { saveDone <- err })
	if err != nil {
		t.Fatalf("StartAsyncPagesFileSave got err %v want nil", err)
	}
	if err := src.SaveTo(ctx, &metadata, &pgalloc.SaveOpts{PagesFile: apfs}); err != nil {
		t.Fatalf("SaveTo got err %v want nil", err)
	}
	apfs.MemoryFilesDone()
	if err := <-saveDone; err != nil {
		t.Fatalf("async page save got err %v want nil", err)
	}

	restoreFile := func(t *testing.T) *pgalloc.MemoryFile {
		mf := newTestMemoryFile(t)
		apfl, err := pgalloc.StartAsyncPagesFileLoad(stateio.NewPagesFileFDReaderDefault(open(), 1), func(error) {}, nil, pgalloc.AsyncPagesFileLoadOpts{OnDemand: true, SharedViews: true})
		if err != nil {
			t.Fatalf("StartAsyncPagesFileLoad got err %v want nil", err)
		}
		if err := mf.LoadFrom(ctx, bytes.NewReader(metadata.Bytes()), &pgalloc.LoadOpts{PagesFile: apfl}); err != nil {
			t.Fatalf("LoadFrom got err %v want nil", err)
		}
		apfl.MemoryFilesDone()
		files := mf.LayerFiles()
		t.Cleanup(func() { files.Close() })
		return mf
	}
	shared := func(t *testing.T, mf *pgalloc.MemoryFile, as platform.AddressSpace) (*MemoryManager, []hostarch.Addr) {
		t.Helper()
		mm := testMemoryManager(ctx, t)
		mm.mf = mf
		mm.as = as
		t.Cleanup(func() { mm.DecUsers(ctx) })
		source := &testSharedSource{NewSpecialMappable("shared", mf, fr)}
		t.Cleanup(func() { source.DecRef(ctx) })
		addrs := make([]hostarch.Addr, 2)
		for i := range addrs {
			addr, err := mm.MMap(ctx, memmap.MMapOpts{
				Length: size, MappingIdentity: source, Mappable: source,
				Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess,
			})
			if err != nil {
				t.Fatal(err)
			}
			addrs[i] = addr
		}
		return mm, addrs
	}
	t.Run("SharedViewRefused", func(t *testing.T) {
		mf := restoreFile(t)
		as := &refusingSharedAS{testSharedAS: &testSharedAS{layerAddressSpace: &layerAddressSpace{mf: mf}}}
		mm, addrs := shared(t, mf, as)
		unit := mf.AsyncLoadUnit()
		fault := addrs[0] + hostarch.Addr(unit)
		if err := mm.HandleUserFault(ctx, fault, hostarch.Read, 0); err != nil {
			t.Fatal(err)
		}
		want := (fault &^ hostarch.Addr(unit-1)).MustToRange(unit)
		if !as.attempt.Contains(fault) || as.attempt.Length() <= hostarch.Addr(unit) || as.local != want {
			t.Fatalf("attempt %v, fallback %v, want normal load window %v", as.attempt, as.local, want)
		}
		if stats := mf.RestoreStats(); stats["views"] != 0 || stats["loaded_bytes"] != unit {
			t.Fatalf("unexpected fallback stats: %v", stats)
		}
	})
	t.Run("SharedPin", func(t *testing.T) {
		mf := restoreFile(t)
		as := &testSharedAS{layerAddressSpace: &layerAddressSpace{mf: mf, layers: make(map[hostarch.Addr]struct{})}}
		mm, addrs := shared(t, mf, as)
		mm.faultCooldown.Store(2)
		for _, addr := range addrs {
			if err := mm.HandleUserFault(ctx, addr, hostarch.Read, 0); err != nil {
				t.Fatal(err)
			}
			if _, ok := as.layers[addr]; !ok {
				t.Fatal("expected borrowed alias")
			}
		}
		if got := mm.faultCooldown.Load(); got != 0 {
			t.Fatalf("cooldown after reads=%d", got)
		}
		prs, err := mm.Pin(ctx, addrs[0].MustToRange(pageSize), hostarch.ReadWrite, false)
		if err != nil {
			t.Fatal(err)
		}
		defer Unpin(prs)
		if len(prs) != 1 {
			t.Fatalf("pin count=%d", len(prs))
		}
		// The last page is outside both temporary read windows.
		// Its on-demand I/O must complete while the writer waits
		// for the platform to revoke the first page.
		if size > 2<<20 {
			as.onRevoke = func() {
				done := make(chan error, 1)
				go func() {
					_, err := mf.DataFD(memmap.FileRange{Start: fr.End - pageSize, End: fr.End})
					done <- err
				}()
				select {
				case err := <-done:
					if err != nil {
						t.Error(err)
					}
				case <-time.After(5 * time.Second):
					t.Error("unrelated I/O blocked")
				}
			}
		}
		ims, err := prs[0].File.MapInternal(prs[0].FileRange(), hostarch.ReadWrite)
		if err != nil {
			t.Fatal(err)
		}
		for _, addr := range addrs {
			if _, ok := as.layers[addr]; ok {
				t.Fatal("borrowing across writable pin access")
			}
		}
		if _, err := safemem.CopySeq(ims, safemem.BlockSeqOf(safemem.BlockFromSafeSlice([]byte{42}))); err != nil {
			t.Fatal(err)
		}
		got := []byte{0}
		if _, err := mm.CopyIn(ctx, addrs[1], got, usermem.IOOpts{}); err != nil || got[0] != 42 {
			t.Fatalf("pinned write read back %v, %v", got, err)
		}
	})
	restore := func(t *testing.T) (*MemoryManager, *layerAddressSpace, hostarch.Addr) {
		mf := restoreFile(t)
		mm := testMemoryManager(ctx, t)
		mm.mf = mf // mm has no mappings yet.
		as := &layerAddressSpace{mf: mf, layers: make(map[hostarch.Addr]struct{})}
		mm.as = as
		t.Cleanup(func() { mm.DecUsers(ctx) })
		addr, err := mm.MMap(ctx, memmap.MMapOpts{
			Addr:     0x40000000,
			Fixed:    true,
			Length:   size,
			Private:  true,
			Perms:    hostarch.ReadWrite,
			MaxPerms: hostarch.AnyAccess,
		})
		if err != nil {
			t.Fatalf("MMap got err %v want nil", err)
		}
		if err := mm.MProtect(addr+readOnly, size-uint64(readOnly), hostarch.Read, false); err != nil {
			t.Fatalf("MProtect got err %v want nil", err)
		}
		mm.activeMu.Lock()
		for _, p := range []struct {
			ar    hostarch.AddrRange
			perms hostarch.AccessType
		}{
			{hostarch.AddrRange{addr, addr + readOnly}, hostarch.ReadWrite},
			{hostarch.AddrRange{addr + readOnly, addr + hostarch.Addr(size)}, hostarch.Read},
		} {
			mm.pmas.Insert(mm.pmas.FindGap(p.ar.Start), p.ar, pma{
				file:           mf,
				off:            fr.Start + uint64(p.ar.Start-addr),
				translatePerms: hostarch.AnyAccess,
				effectivePerms: p.perms,
				maxPerms:       hostarch.AnyAccess,
				private:        true,
				huge:           true,
			})
			mm.addRSSLocked(p.ar)
		}
		mm.activeMu.Unlock()
		mm.TrackWrites(false /* unmapLayers */)
		if err := mm.HandleUserFault(ctx, addr, hostarch.Read, 0); err != nil {
			t.Fatalf("HandleUserFault got err %v want nil", err)
		}
		if got, want := len(as.layers), int(size/pageSize); got != want {
			t.Fatalf("got %d pages mapped from the checkpoint, want %d", got, want)
		}
		return mm, as, addr
	}
	check := func(t *testing.T, mm *MemoryManager, as *layerAddressSpace, addr hostarch.Addr, changed hostarch.AddrRange, want byte) {
		t.Helper()
		for page := range as.layers {
			if changed.Contains(page) {
				t.Errorf("changed page %#x is mapped from the checkpoint", page-addr)
			}
		}
		got := make([]byte, size)
		if _, err := mm.CopyIn(ctx, addr, got, usermem.IOOpts{}); err != nil {
			t.Fatalf("CopyIn got err %v want nil", err)
		}
		for off := uint64(0); off < size; off += pageSize {
			wantByte := byte(1)
			if changed.Contains(addr + hostarch.Addr(off)) {
				wantByte = want
			}
			if got[off] != wantByte {
				t.Fatalf("offset %#x: got %d, want %d", off, got[off], wantByte)
			}
		}
		checkPMAPerms(t, mm)
	}

	for _, load := range []bool{false, true} {
		t.Run(fmt.Sprintf("Write/loaded=%t", load), func(t *testing.T) {
			mm, as, addr := restore(t)
			if load {
				if _, err := mm.CopyIn(ctx, addr, make([]byte, size), usermem.IOOpts{}); err != nil {
					t.Fatalf("CopyIn got err %v want nil", err)
				}
			}
			last := hostarch.AddrRange{addr + readOnly - pageSizeAddr, addr + readOnly}
			if _, err := mm.CopyOut(ctx, last.Start, bytes.Repeat([]byte{2}, pageSizeInt), usermem.IOOpts{}); err != nil {
				t.Fatalf("CopyOut got err %v want nil", err)
			}
			check(t, mm, as, addr, last, 2)
			if err := mm.HandleUserFault(ctx, last.End, hostarch.Write, 0); err == nil {
				t.Errorf("HandleUserFault allowed writing to a read-only mapping")
			}
		})
	}
	for _, tc := range []struct {
		name       string
		start, end hostarch.Addr
	}{
		{"SmallRange", 3 * pageSizeAddr, 7 * pageSizeAddr},
		{"AcrossMappings", readOnly - 2*pageSizeAddr, readOnly + 3*pageSizeAddr},
		{"AcrossHugePages", huge - 2*pageSizeAddr, huge + 2*pageSizeAddr},
		{"WholeHugePage", pageSizeAddr, hostarch.Addr(size)},
	} {
		t.Run("Decommit/"+tc.name, func(t *testing.T) {
			mm, as, addr := restore(t)
			changed := hostarch.AddrRange{addr + tc.start, addr + tc.end}
			if err := mm.Decommit(changed.Start, uint64(changed.Length())); err != nil {
				t.Fatalf("Decommit got err %v want nil", err)
			}
			check(t, mm, as, addr, changed, 0)
		})
	}
	blockedView := func(t *testing.T, readBeforeRetry bool) {
		mm, layers, addr := restore(t)
		// Simulate a backing file that cannot service a partial huge
		// page decommit by blocking revocation in a second address space.
		other := &testSharedAS{
			layerAddressSpace: &layerAddressSpace{mf: mm.mf, layers: make(map[hostarch.Addr]struct{})},
			failUnmap:         true,
		}
		ar := (addr + 3*pageSizeAddr).MustToRange(pageSize)
		start := fr.Start + uint64(ar.Start-addr)
		if !mm.mf.TrySharedView(other, ar, memmap.FileRange{Start: start, End: start + pageSize}, ar.Start) {
			t.Fatal("missing checkpoint view")
		}
		defer mm.mf.ForgetSharedViews(other, hostarch.AddrRange{})
		if err := mm.Decommit(ar.Start, pageSize); !linuxerr.Equals(linuxerr.ENOMEM, err) {
			t.Fatalf("Decommit got %v, want ENOMEM", err)
		}
		if _, ok := other.layers[ar.Start]; !ok {
			t.Fatal("blocked view disappeared")
		}
		other.failUnmap = false
		if readBeforeRetry {
			// Reading also revokes the view. Exercise both orders.
			check(t, mm, layers, addr, hostarch.AddrRange{}, 0)
			if _, ok := other.layers[ar.Start]; ok {
				t.Fatal("view still mapped after reading local data")
			}
		}
		if err := mm.Decommit(ar.Start, pageSize); err != nil {
			t.Fatalf("retry: %v", err)
		}
		if _, ok := other.layers[ar.Start]; ok {
			t.Fatal("view still mapped after successful decommit")
		}
		check(t, mm, layers, addr, ar, 0)
	}
	t.Run("Decommit/BlockedView/ReadFirst", func(t *testing.T) { blockedView(t, true) })
	t.Run("Decommit/BlockedView/RetryFirst", func(t *testing.T) { blockedView(t, false) })
	t.Run("MappingPressure", func(t *testing.T) {
		mm, layers, addr := restore(t)
		as := &pressureAS{AddressSpace: layers, failures: []error{unix.ENOMEM}}
		mm.as = as
		page := addr + 3*pageSizeAddr
		if err := mm.HandleUserFault(ctx, page, hostarch.Read, 0); err != nil {
			t.Fatal(err)
		}
		if len(as.maps) != 2 || as.maps[1].addr != page || as.maps[1].fr.Length() != pageSize || as.maps[1].at != hostarch.Read {
			t.Fatalf("want a single read-only page on retry, got %+v", as.maps)
		}
		if _, ok := layers.layers[page]; !ok || len(layers.layers) != 1 {
			t.Fatalf("want only the faulting page mapped from the checkpoint, got %v", layers.layers)
		}
		if as.maps[1].fr.Start != as.maps[0].fr.Start+uint64(page-as.maps[0].addr) {
			t.Fatalf("incorrect checkpoint offset on retry: %+v", as.maps)
		}
		if _, err := mm.CopyOut(ctx, page, bytes.Repeat([]byte{2}, pageSizeInt), usermem.IOOpts{}); err != nil {
			t.Fatal(err)
		}
		check(t, mm, layers, addr, page.MustToRange(pageSize), 2)
		// A different restore must still see the original checkpoint.
		other, otherLayers, base := restore(t)
		check(t, other, otherLayers, base, hostarch.AddrRange{}, 0)
	})
	t.Run("UnmapLayers", func(t *testing.T) {
		mm, as, addr := restore(t)
		mm.TrackWrites(true /* unmapLayers */)
		if len(as.layers) != 0 {
			t.Errorf("%d pages are still mapped from the checkpoint", len(as.layers))
		}
		check(t, mm, as, addr, hostarch.AddrRange{}, 0)
	})
}

type pressureMap struct {
	addr hostarch.Addr
	fr   memmap.FileRange
	at   hostarch.AccessType
}

// pressureAS injects mapping failures without changing host resource limits.
type pressureAS struct {
	platform.AddressSpace
	failures  []error
	maps      []pressureMap
	failUnmap bool
	retried   hostarch.AddrRange
	evicted   []hostarch.AddrRange
}

func (as *pressureAS) MapFile(addr hostarch.Addr, f memmap.File, fr memmap.FileRange, at hostarch.AccessType, precommit bool) error {
	as.maps = append(as.maps, pressureMap{addr, fr, at})
	if len(as.failures) > 0 {
		err := as.failures[0]
		as.failures = as.failures[1:]
		if err != nil {
			return err
		}
	}
	return as.AddressSpace.MapFile(addr, f, fr, at, precommit)
}

func (as *pressureAS) TryUnmap(ar hostarch.AddrRange) bool {
	if as.failUnmap {
		return false
	}
	as.AddressSpace.Unmap(ar.Start, uint64(ar.Length()))
	return true
}

func (as *pressureAS) Unmap(addr hostarch.Addr, length uint64) {
	as.AddressSpace.Unmap(addr, length)
	as.retried = addr.MustToRange(length)
}

func (as *pressureAS) Evict(ar hostarch.AddrRange) {
	as.AddressSpace.Unmap(ar.Start, uint64(ar.Length()))
	as.evicted = append(as.evicted, ar)
}

type retryableTestFile struct{ memmap.File }

func (retryableTestFile) CanRetryMapping() bool { return true }

func TestRetryableFilePressure(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	fr, err := mm.mf.Allocate(3*pageSize, pgalloc.AllocOpts{})
	if err != nil {
		t.Fatal(err)
	}
	m := &bufferedIOFallbackMappable{
		SpecialMappable: NewSpecialMappable("regular", mm.mf, fr),
		file:            retryableTestFile{mm.mf},
	}
	defer m.DecRef(ctx)
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:          3 * pageSize,
		MappingIdentity: m,
		Mappable:        m,
		Perms:           hostarch.Read,
		MaxPerms:        hostarch.Read,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mm.CopyIn(ctx, addr, make([]byte, 3*pageSizeInt), usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	// Supply a separate MemoryFile mapping to make room for the retry.
	other, err := mm.MMap(ctx, memmap.MMapOpts{
		Length: pageSize, Private: true, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mm.HandleUserFault(ctx, other, hostarch.Write, 0); err != nil {
		t.Fatal(err)
	}
	as := &pressureAS{AddressSpace: mm.as, failures: []error{unix.ENOMEM}}
	mm.as = as
	if err := mm.HandleUserFault(ctx, addr+pageSizeAddr, hostarch.Read, 0); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(as.evicted, []hostarch.AddrRange{other.MustToRange(pageSize)}) {
		t.Fatalf("expected to evict only the MemoryFile mapping, got %v", as.evicted)
	}
	if len(as.maps) != 2 || as.maps[0].fr.Length() != 3*pageSize || as.maps[0] != as.maps[1] || as.maps[1].at != hostarch.Read {
		t.Fatalf("unexpected eviction or retry: evicted %v, maps %+v", as.evicted, as.maps)
	}
}

func TestMappingPressure(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	as := &pressureAS{AddressSpace: mm.as}
	mm.as = as
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   3 * pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := bytes.Repeat([]byte{0x42}, 3*pageSizeInt)
	if _, err := mm.CopyOut(ctx, addr, want, usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}

	// A mapping backed by a different file must survive the eviction.
	fr, err := mm.mf.Allocate(pageSize, pgalloc.AllocOpts{})
	if err != nil {
		t.Fatal(err)
	}
	m := &bufferedIOFallbackMappable{
		SpecialMappable: NewSpecialMappable("other", mm.mf, fr),
		file:            &bufferedIOFallbackFile{MemoryFile: mm.mf},
	}
	defer m.DecRef(ctx)
	other, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:          pageSize,
		MappingIdentity: m,
		Mappable:        m,
		Perms:           hostarch.ReadWrite,
		MaxPerms:        hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mm.EnsurePMAsExist(ctx, other, int64(pageSize), usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}

	// A second evictable range must not be coalesced across other.
	last, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mm.HandleUserFault(ctx, last, hostarch.Write, 0); err != nil {
		t.Fatal(err)
	}
	as.maps = nil
	rss := mm.ResidentSetSize()
	wantEvicted := []hostarch.AddrRange{addr.MustToRange(3 * pageSize), last.MustToRange(pageSize)}
	checkFault := func(a hostarch.Addr, failure, wantErr error, wantMaps int, evict bool) {
		t.Helper()
		as.failures, as.maps, as.evicted = nil, nil, nil
		if failure != nil {
			as.failures = []error{failure}
		}
		if err := mm.HandleUserFault(ctx, a, hostarch.Read, 0); err != wantErr {
			t.Fatalf("fault at %#x: got %v, want %v", a, err, wantErr)
		}
		if len(as.maps) != wantMaps {
			t.Fatalf("got %d maps, want %d", len(as.maps), wantMaps)
		}
		if evict {
			if !slices.Equal(as.evicted, wantEvicted) {
				t.Errorf("evicted %v, want %v", as.evicted, wantEvicted)
			}
		} else if len(as.evicted) != 0 {
			t.Errorf("unexpected eviction: %v", as.evicted)
		}
		if wantMaps == 2 {
			first, retry := as.maps[0], as.maps[1]
			offset := first.fr.Start + uint64(a-first.addr)
			if retry.addr != a || retry.fr.Length() != pageSize || retry.fr.Start != offset || retry.at != first.at {
				t.Errorf("retry mapped %+v, want only the faulting page at %#x with offset %#x and permissions %v", retry, a, offset, first.at)
			}
		}
		if got := mm.ResidentSetSize(); got != rss {
			t.Errorf("RSS changed from %d to %d", rss, got)
		}
	}
	checkFault(addr, nil, nil, 1, false)
	checkFault(addr, unix.EIO, unix.EIO, 1, false)
	checkFault(other, unix.ENOMEM, unix.ENOMEM, 1, false)
	checkFault(addr+pageSizeAddr, unix.ENOMEM, nil, 2, true)
	// An immediate second pressure fault must not evict the page we
	// just installed. A single page may still fit even if the PMA does not.
	checkFault(addr, unix.ENOMEM, nil, 2, false)
	checkFault(last, unix.ENOMEM, unix.ENOMEM, 1, false)
	// A long scan may need multiple evictions with no explicit unmap.
	for i := 1; i < faultsBeforeEviction-1; i++ {
		checkFault(addr, unix.ENOMEM, nil, 2, false)
	}
	checkFault(last, unix.ENOMEM, unix.ENOMEM, 1, false)
	checkFault(last, nil, nil, 1, false)
	checkFault(last, unix.ENOMEM, nil, 2, true)

	as.failUnmap, as.evicted = true, nil
	middle := hostarch.AddrRange{Start: addr + pageSizeAddr, End: addr + 2*pageSizeAddr}
	if err := mm.MUnmap(ctx, middle.Start, pageSize); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(as.evicted, wantEvicted) || as.retried != middle {
		t.Fatalf("evicted %v, retried %v, want %v and %v", as.evicted, as.retried, wantEvicted, middle)
	}
	if got := mm.ResidentSetSize(); got != rss-pageSize {
		t.Errorf("RSS: got %d, want %d", got, rss-pageSize)
	}
	// An explicit unmap allows another eviction, but a persistent error
	// must be returned after a single retry.
	as.failures, as.maps = []error{unix.ENOMEM, unix.ENOMEM}, nil
	if err := mm.HandleUserFault(ctx, addr, hostarch.Read, 0); err != unix.ENOMEM || len(as.maps) != 2 {
		t.Fatalf("persistent failure: got %v after %d maps, want ENOMEM after 2", err, len(as.maps))
	}
	for _, a := range []hostarch.Addr{addr, middle.End} {
		got := make([]byte, pageSizeInt)
		if _, err := mm.CopyIn(ctx, a, got, usermem.IOOpts{}); err != nil || !bytes.Equal(got, want[:pageSizeInt]) {
			t.Errorf("page at %#x did not retain its contents: %v", a, err)
		}
	}
}

// TestMappingPressureDuringFork checks that eviction cannot leave writable
// platform mappings behind when the PMAs become copy-on-write.
func TestMappingPressureDuringFork(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mm.CopyOut(ctx, addr, []byte{1}, usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	if err := mm.HandleUserFault(ctx, addr, hostarch.Write, 0); err != nil {
		t.Fatal(err)
	}
	as := &pressureAS{AddressSpace: mm.as, failUnmap: true}
	mm.as = as
	child, err := mm.Fork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer child.DecUsers(ctx)
	want := hostarch.AddrRange{Start: addr, End: addr + pageSizeAddr}
	if len(as.evicted) != 1 || as.evicted[0] != want || as.retried != want {
		t.Fatalf("fork evicted %v, retried %v, want %v", as.evicted, as.retried, want)
	}
	as.failures = []error{unix.ENOMEM}
	if err := mm.HandleUserFault(ctx, addr, hostarch.Read, 0); err != nil {
		t.Fatal(err)
	}
	if len(as.maps) != 2 || as.maps[0] != as.maps[1] || as.maps[1].at != hostarch.Read {
		t.Fatalf("got %+v, want two identical read-only mappings", as.maps)
	}
	as.failUnmap = false
	if _, err := mm.CopyOut(ctx, addr, []byte{2}, usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	var got [1]byte
	if _, err := child.CopyIn(ctx, addr, got[:], usermem.IOOpts{}); err != nil || got[0] != 1 {
		t.Errorf("child read got %v, %v, want [1], nil", got, err)
	}
}

// TestMappingPressureLaterWindow fails the second MapFile of a single
// fault. Recovery must leave the faulting page in the first window mapped.
func TestMappingPressureLaterWindow(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	// Exceed mapASLocked's singleMapThreshold without committing memory.
	fr, err := mm.mf.Allocate((1<<30)+pageSize, pgalloc.AllocOpts{Mode: pgalloc.AllocateUncommitted})
	if err != nil {
		t.Fatal(err)
	}
	m := NewSpecialMappable("large", mm.mf, fr)
	defer m.DecRef(ctx)
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:          fr.Length(),
		MappingIdentity: m,
		Mappable:        m,
		Perms:           hostarch.ReadWrite,
		MaxPerms:        hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mm.EnsurePMAsExist(ctx, addr, int64(fr.Length()), usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	as := &pressureAS{AddressSpace: mm.as, failures: []error{nil, unix.ENOMEM}}
	mm.as = as
	if err := mm.HandleUserFault(ctx, addr, hostarch.Read, 0); err != nil {
		t.Fatal(err)
	}
	if len(as.maps) != 3 || as.maps[1].addr <= addr || as.maps[2].addr != addr || as.maps[2].fr.Length() != pageSize {
		t.Fatalf("got %+v, want two windows followed by a retry of the first page", as.maps)
	}
}

func TestSharedWriteStream(t *testing.T) {
	const u = hostarch.Addr(128 << 10)
	w := hostarch.AddrRange{0, 30 * u}
	for _, reverse := range []bool{false, true} {
		var s sharedWriteStream
		for _, want := range []struct{ i, end hostarch.Addr }{{0, 0}, {1, 0}, {2, 0}, {3, 0}, {4, 6}, {6, 9}, {9, 13}, {13, 19}, {19, 27}, {27, 30}, {1, 0}} {
			start := want.i * u
			batch := hostarch.AddrRange{}
			if want.end != 0 {
				batch = hostarch.AddrRange{start, want.end * u}
			}
			if reverse {
				start = w.End - start - pageSizeAddr
				if batch.Length() != 0 {
					batch = hostarch.AddrRange{w.End - batch.End, w.End - batch.Start}
				}
			}
			page := start.MustToRange(pageSize)
			if got := s.next(page, w, u); got != batch {
				t.Errorf("reverse %t, page %v: got %v, want %v", reverse, page, got, batch)
			}
		}
	}
	t.Run("both edges", func(t *testing.T) {
		var s sharedWriteStream
		for _, i := range []hostarch.Addr{8, 9, 10, 11, 12, 14, 17, 21} {
			s.next((i * u).MustToRange(pageSize), w, u)
		}
		// The forward run covered [8u, 27u). A write just below
		// its other edge also continues this span, up to the cap.
		page := (8*u - pageSizeAddr).MustToRange(pageSize)
		if got, want := s.next(page, w, u), (hostarch.AddrRange{0, 8 * u}); got != want {
			t.Errorf("opposite edge: got %v, want %v", got, want)
		}
	})
	var s sharedWriteStream
	for i := hostarch.Addr(0); i < 16; i += 2 {
		if got := s.next((i * u).MustToRange(pageSize), w, u); got.Length() != 0 {
			t.Fatalf("batched sparse write at %d: %v", i, got)
		}
	}
	for i := hostarch.Addr(0); i < 4; i++ {
		s.next((i * u).MustToRange(pageSize), w, u)
	}
	if got := s.next((4 * u).MustToRange(pageSize), hostarch.AddrRange{4 * u, w.End}, u); got.Length() != 0 {
		t.Fatalf("carried prediction into another range: %v", got)
	}
}
