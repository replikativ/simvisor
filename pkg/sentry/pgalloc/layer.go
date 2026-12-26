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

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	pgallocpb "gvisor.dev/gvisor/pkg/sentry/pgalloc/pgalloc_metadata_go_proto"
	"gvisor.dev/gvisor/pkg/sentry/state/stateio"
)

// checkpointLayer describes the last checkpoint that a MemoryFile was restored
// from, which incremental checkpoints refer to.
type checkpointLayer struct {
	// files are the pages files of the checkpoint and those that it is based
	// on.
	files *stateio.LayerFiles

	// ranges are the pages that were committed in the checkpoint and the
	// offsets of their contents in files, in order.
	ranges []baseRange
}

// setLayer makes l the checkpoint that later incremental checkpoints of f
// refer to.
func (f *MemoryFile) setLayer(l *checkpointLayer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.layer = l
}

// LayerFiles returns the pages files that f was restored from, or nil if there are none that incremental checkpoints can refer to.
func (f *MemoryFile) LayerFiles() *stateio.LayerFiles {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.layer == nil {
		return nil
	}
	return f.layer.files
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
