// Copyright 2026 The gVisor Authors.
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

package pgalloc

import (
	"bytes"
	"fmt"
	"math/bits"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	pgallocpb "gvisor.dev/gvisor/pkg/sentry/pgalloc/pgalloc_metadata_go_proto"
	"gvisor.dev/gvisor/pkg/sentry/state/stateio"
)

// checkpointLayer describes the last checkpoint that a MemoryFile was restored
// from or continues from, which incremental checkpoints refer to.
type checkpointLayer struct {
	// files are the pages files of the checkpoint and those that it is based
	// on.
	files *stateio.LayerFiles

	// ranges are the pages that were committed in the checkpoint and the
	// offsets of their contents in files, in order.
	ranges []baseRange
}

// pageSet is a set of pages of a MemoryFile, as a bitmap.
type pageSet []uint64

// forEachWord calls fn with the index and mask of each word that has pages in
// fr.
func forEachWord(fr memmap.FileRange, fn func(i int, mask uint64)) {
	first, end := fr.Start/uint64(hostarch.PageSize), fr.End/uint64(hostarch.PageSize)
	for first < end {
		n := min(64-first%64, end-first)
		fn(int(first/64), (^uint64(0)>>(64-n))<<(first%64))
		first += n
	}
}

func (s *pageSet) add(fr memmap.FileRange) {
	if words := int((fr.End/uint64(hostarch.PageSize) + 63) / 64); words > len(*s) {
		*s = append(*s, make([]uint64, words-len(*s))...)
	}
	forEachWord(fr, func(i int, mask uint64) { (*s)[i] |= mask })
}

func (s pageSet) remove(fr memmap.FileRange) {
	if fr.End = min(fr.End, uint64(len(s))*64*uint64(hostarch.PageSize)); fr.Start >= fr.End {
		return
	}
	forEachWord(fr, func(i int, mask uint64) { s[i] &^= mask })
}

// split calls fn on the parts of fr in order, with in set for those in s.
func (s pageSet) split(fr memmap.FileRange, fn func(part memmap.FileRange, in bool)) {
	page, end := fr.Start/uint64(hostarch.PageSize), fr.End/uint64(hostarch.PageSize)
	for page < end {
		first := page
		in := s.has(page)
		for page < end && s.has(page) == in {
			// Skip the rest of the word that is the same.
			word := uint64(0)
			if i := page / 64; i < uint64(len(s)) {
				word = s[i]
			}
			if in {
				word = ^word
			}
			page += min(uint64(bits.TrailingZeros64(word>>(page%64))), 64-page%64)
		}
		page = min(page, end)
		fn(memmap.FileRange{first * uint64(hostarch.PageSize), page * uint64(hostarch.PageSize)}, in)
	}
}

func (s pageSet) has(page uint64) bool {
	return page/64 < uint64(len(s)) && s[page/64]&(1<<(page%64)) != 0
}

// TracksChanges returns true if MarkUnchanged may be used, such that writers
// that hold references on pages that they don't write to yet should call
// OwnForWrite with small ranges.
func (f *MemoryFile) TracksChanges() bool {
	return f.tracksChanges.Load()
}

// MarkUnchanged records that the pages in fr have the contents that they had
// in the checkpoint that f was restored from or continues from, until they are
// allocated again, decommitted or passed to OwnForWrite. Incremental
// checkpoints then don't need to look at them.
//
// Preconditions:
//   - At least one reference must be held on all pages in fr.
//   - The pages have not changed since the checkpoint.
//   - All holders of references on pages in fr call OwnForWrite before they
//     write to them.
func (f *MemoryFile) MarkUnchanged(fr memmap.FileRange) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unchanged.add(fr)
}

// OwnForWrite is equivalent to HasUniqueRef. If it returns true, the caller may
// write to the pages in fr.
//
// Preconditions: As for HasUniqueRef.
func (f *MemoryFile) OwnForWrite(fr memmap.FileRange) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.hasUniqueRefLocked(fr) {
		return false
	}
	f.unchanged.remove(fr)
	return true
}

// setLayer makes l the checkpoint that later incremental checkpoints of f
// refer to. All pages may have changed since until MarkUnchanged is called.
func (f *MemoryFile) setLayer(l *checkpointLayer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.layer = l
	f.unchanged = nil
	f.tracksChanges.Store(true)
}

// LayerFiles returns the pages files that f was restored from or continues
// from, or nil if there are none that incremental checkpoints can refer to.
func (f *MemoryFile) LayerFiles() *stateio.LayerFiles {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.layer == nil {
		return nil
	}
	return f.layer.files
}

// ContinueFromSave makes the last checkpoint, which was saved with
// SaveOpts.Rebase, the one that later incremental checkpoints refer to.
//
// Preconditions:
//   - SaveTo succeeded, and all pages have been written.
//   - f has not been accessed since SaveTo.
//   - files provides the pages file with number SaveOpts.OwnLayer, and those
//     with lower numbers.
func (f *MemoryFile) ContinueFromSave(files *stateio.LayerFiles) {
	ranges := f.savedRanges
	f.savedRanges = nil
	f.setLayer(&checkpointLayer{files: files, ranges: ranges})
}

// layerFile is a pages file as a memmap.File that can only be mapped for
// reading, into the address spaces of applications.
type layerFile struct {
	memmap.NoMapInternal

	fd int
}

// IncRef implements memmap.File.IncRef. Pages files don't change, and stay
// open for as long as a MemoryFile refers to them, so pages are not counted.
func (layerFile) IncRef(memmap.FileRange, uint32) {}

// DecRef implements memmap.File.DecRef.
func (layerFile) DecRef(memmap.FileRange) {}

// DataFD implements memmap.File.DataFD.
func (lf layerFile) DataFD(memmap.FileRange) (int, error) { return lf.fd, nil }

// FD implements memmap.File.FD.
func (lf layerFile) FD() int { return lf.fd }

// UnloadedLayer returns the file and range that has the contents of the first
// pages of fr if they have not been loaded, or nil and the range of the first
// pages that have been loaded.
//
// The returned file is only to be mapped for reading, instead of f, which
// allows sandboxes that were restored from the same checkpoint to share the
// pages. Unlike other uses of f, this doesn't load them. The caller must unmap
// it before the pages change, which OwnForWrite announces.
//
// Preconditions:
//   - fr.Length() > 0.
//   - At least one reference must be held on all pages in fr.
//   - All holders of references on pages in fr call OwnForWrite before they
//     write to them.
func (f *MemoryFile) UnloadedLayer(fr memmap.FileRange) (memmap.File, memmap.FileRange) {
	amfl := f.asyncPageLoad.Load()
	if amfl == nil || amfl.pf.layerFiles == nil {
		return nil, fr
	}
	amfl.pf.mu.Lock()
	defer amfl.pf.mu.Unlock()
	ulseg := amfl.unloaded.LowerBoundSegment(fr.Start)
	if !ulseg.Ok() || ulseg.Start() >= fr.End {
		return nil, fr
	}
	if ulseg.Start() > fr.Start {
		return nil, memmap.FileRange{fr.Start, ulseg.Start()}
	}
	off := ulseg.ValuePtr().off + (fr.Start - ulseg.Start())
	end := ulseg.End()
	for next := ulseg.NextSegment(); next.Ok() && next.Start() == end && end < fr.End && next.ValuePtr().off == off+(end-fr.Start); next = next.NextSegment() {
		end = next.End()
	}
	fd, fdOff := amfl.pf.layerFiles.At(off)
	f.mapsLayers.Store(true)
	return layerFile{fd: int(fd)}, memmap.FileRange{fdOff, fdOff + min(end, fr.End) - fr.Start}
}

// MapsLayers returns true if UnloadedLayer ever returned a file.
func (f *MemoryFile) MapsLayers() bool {
	return f.mapsLayers.Load()
}

// onDemandWriteUnit is the size of the ranges that become private when a page in
// them that has not been loaded is first written to.
const onDemandWriteUnit = 16 << 10

// WriteUnit returns the size of the ranges that should be passed to OwnForWrite
// to write to pages in fr: small if that will load them.
func (f *MemoryFile) WriteUnit(fr memmap.FileRange) uint64 {
	if amfl := f.asyncPageLoad.Load(); amfl != nil && amfl.pf.onDemand {
		amfl.pf.mu.Lock()
		defer amfl.pf.mu.Unlock()
		if !amfl.unloaded.IsEmptyRange(fr) {
			return onDemandWriteUnit
		}
	}
	return uint64(hostarch.HugePageSize)
}

// importBaseRanges returns the ranges of pages whose contents are in earlier
// pages files, after checking that pagesFile provides these files.
func importBaseRanges(pb *pgallocpb.MemoryFileMetadataProto, pagesFile *AsyncPagesFileLoad) ([]baseRange, error) {
	if pb.OwnLayer != 0 && (pagesFile == nil || pagesFile.layerFiles == nil) {
		return nil, fmt.Errorf("an incremental checkpoint can only be restored on demand, from local files")
	}
	if pagesFile != nil && pb.OwnLayer+1 != pagesFile.layers {
		return nil, fmt.Errorf("checkpoint needs %d pages files, got %d", pb.OwnLayer+1, pagesFile.layers)
	}
	if len(pb.BaseRanges) == 0 {
		return nil, nil
	}
	if uint64(len(pb.BaseFiles)) != pb.OwnLayer {
		return nil, fmt.Errorf("checkpoint describes %d of %d earlier pages files", len(pb.BaseFiles), pb.OwnLayer)
	}
	ids, err := pagesFile.layerFiles.IDs(len(pb.BaseFiles))
	if err != nil {
		return nil, err
	}
	for i, want := range pb.BaseFiles {
		if ids[i].Size != want.Size || !bytes.Equal(ids[i].Digest[:], want.Digest) {
			return nil, fmt.Errorf("pages file %d is not the one that the checkpoint refers to (%d bytes, expected %d)", i, ids[i].Size, want.Size)
		}
	}
	var base []baseRange
	end := uint64(0)
	for _, br := range pb.BaseRanges {
		fr := memmap.FileRange{br.Start, br.End}
		if !fr.WellFormed() || fr.Length() == 0 || !hostarch.IsPageAligned(fr.Start) || !hostarch.IsPageAligned(fr.End) || fr.Start < end {
			return nil, fmt.Errorf("invalid range %v of pages in earlier pages files", fr)
		}
		end = fr.End
		layer, off := stateio.SplitLayerOffset(br.Offset)
		if layer >= pb.OwnLayer || !hostarch.IsPageAligned(off) || fr.Length() > ids[layer].Size || off > ids[layer].Size-fr.Length() {
			return nil, fmt.Errorf("invalid offset %#x in pages file %d for pages %v", off, layer, fr)
		}
		if _, err := stateio.LayerOffset(layer, off+fr.Length()-1); err != nil {
			return nil, err
		}
		base = append(base, baseRange{fr, br.Offset})
	}
	return base, nil
}

// CheckSize returns an error if pages are loaded on demand from local files, and
// the checkpoint's own pages file doesn't have the given size. This detects a
// file of another checkpoint before the application depends on it.
func (apfl *AsyncPagesFileLoad) CheckSize(want uint64) error {
	if apfl.layerFiles == nil {
		return nil
	}
	got, err := apfl.layerFiles.Size(apfl.layerFiles.Len() - 1)
	if err != nil {
		return fmt.Errorf("failed to get size of pages file: %w", err)
	}
	if got != want {
		return fmt.Errorf("pages file has %d bytes, expected %d", got, want)
	}
	return nil
}
