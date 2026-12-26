// Copyright 2025 The gVisor Authors.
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

package stateio

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/aio"
	"gvisor.dev/gvisor/pkg/sentry/hostfd"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sync"
)

// layerShift determines the size of the range of offsets for each file of a
// reader that provides several.
const layerShift = 44

// maxLayerOffset is less than the size of that range, such that offsets in
// different files are never contiguous.
const maxLayerOffset = 1<<layerShift - 1<<16

// LayerOffset returns the offset at which a reader that provides several files
// provides offset off of the file with the given number, starting at 0.
func LayerOffset(layer, off uint64) (uint64, error) {
	if off >= maxLayerOffset || layer >= 1<<(63-layerShift) {
		return 0, fmt.Errorf("offset %#x in pages file %d is too large", off, layer)
	}
	return layer<<layerShift | off, nil
}

// SplitLayerOffset returns the arguments of LayerOffset for its result.
func SplitLayerOffset(off uint64) (uint64, uint64) {
	return off >> layerShift, off & (1<<layerShift - 1)
}

// LayerFiles are host files that provide the offsets defined by LayerOffset.
// They stay open for as long as the process runs, unless Close is called.
type LayerFiles struct {
	fds []int32

	// ids caches the result of IDs.
	idsMu sync.Mutex
	ids   []LayerID
}

// LayerID identifies the contents of a file in LayerFiles.
type LayerID struct {
	// Size is the size of the file in bytes.
	Size uint64

	// Digest is the SHA-256 digest of layerSamples blocks of the file. This
	// detects files that were confused, but not all changes to them.
	Digest [sha256.Size]byte
}

const (
	layerSamples     = 32
	layerSampleBytes = 4096
)

// layerID returns the LayerID of a file.
func layerID(fd int32) (LayerID, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(int(fd), &stat); err != nil {
		return LayerID{}, err
	}
	id := LayerID{Size: uint64(stat.Size)}
	h := sha256.New()
	blocks := id.Size / layerSampleBytes
	samples := min(blocks, layerSamples)
	buf := make([]byte, layerSampleBytes)
	for i := range samples {
		block := i
		if samples > 1 {
			// Include the first and the last block.
			block = (blocks - 1) / (samples - 1) * i
			if i == samples-1 {
				block = blocks - 1
			}
		}
		if _, err := preadFull(fd, buf, int64(block*layerSampleBytes)); err != nil {
			return LayerID{}, err
		}
		h.Write(buf)
	}
	h.Sum(id.Digest[:0])
	return id, nil
}

// IDs returns the LayerIDs of the first n files in l, which must not change
// any more.
func (l *LayerFiles) IDs(n int) ([]LayerID, error) {
	l.idsMu.Lock()
	defer l.idsMu.Unlock()
	for len(l.ids) < n {
		id, err := layerID(l.fds[len(l.ids)])
		if err != nil {
			return nil, fmt.Errorf("failed to identify pages file %d: %w", len(l.ids), err)
		}
		l.ids = append(l.ids, id)
	}
	return slices.Clone(l.ids[:n]), nil
}

// Size returns the size of file i in l.
func (l *LayerFiles) Size(i int) (uint64, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(int(l.fds[i]), &stat); err != nil {
		return 0, err
	}
	return uint64(stat.Size), nil
}

// LayerReader is implemented by AsyncReaders that can provide LayerFiles.
type LayerReader interface {
	// LayerFiles returns the files that the reader reads, which stay open when
	// the reader is closed.
	LayerFiles() (*LayerFiles, error)
}

// Len returns the number of files in l, which may be nil.
func (l *LayerFiles) Len() int {
	if l == nil {
		return 0
	}
	return len(l.fds)
}

// With returns the files in l, which may be nil, followed by fd. It takes
// ownership of fd, and of the files in l.
func (l *LayerFiles) With(fd int32) *LayerFiles {
	if l == nil {
		return &LayerFiles{fds: []int32{fd}}
	}
	l.idsMu.Lock()
	defer l.idsMu.Unlock()
	return &LayerFiles{fds: append(slices.Clone(l.fds), fd), ids: slices.Clone(l.ids)}
}

// CloseLast closes the last file.
func (l *LayerFiles) CloseLast() error {
	return unix.Close(int(l.fds[len(l.fds)-1]))
}

// Close closes the files.
func (l *LayerFiles) Close() error {
	var err error
	for _, fd := range l.fds {
		err = errors.Join(err, unix.Close(int(fd)))
	}
	return err
}

// ReadAt implements io.ReaderAt.ReadAt, for the offsets defined by LayerOffset.
func (l *LayerFiles) ReadAt(p []byte, off int64) (int, error) {
	fd, fdOff := l.at(off)
	return preadFull(fd, p, fdOff)
}

func preadFull(fd int32, p []byte, off int64) (int, error) {
	done := 0
	for done < len(p) {
		n, err := unix.Pread(int(fd), p[done:], off+int64(done))
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return done, err
		}
		if n == 0 {
			return done, io.EOF
		}
		done += n
	}
	return done, nil
}

// At returns the file and the offset in it that l provides at off.
func (l *LayerFiles) At(off uint64) (int32, uint64) {
	fd, fdOff := l.at(int64(off))
	return fd, uint64(fdOff)
}

func (l *LayerFiles) at(off int64) (int32, int64) {
	if len(l.fds) == 1 {
		// Allow all offsets if there is nothing to tell apart.
		return l.fds[0], off
	}
	layer, fdOff := SplitLayerOffset(uint64(off))
	return l.fds[layer], int64(fdOff)
}

// FDReader implements AsyncReader for host file descriptors.
type FDReader struct {
	NoRegisterClientFD

	// files has at least one file.
	files        *LayerFiles
	maxReadBytes uint32
	maxRanges    uint32

	q        *aio.GoQueue
	inflight []fdRead
	cs       []aio.Completion
}

type fdRead struct {
	off   int64
	done  uint64
	total uint64
	dst   LocalClientRanges
}

// NewFDReader returns a FDReader that reads from the given host
// file descriptor. It takes ownership of the file descriptor.
//
// Note that FDReader.MaxReadBytes()/MaxRanges() may be less than the specified
// maxReadBytes/maxRanges respectively, due to implementation constraints.
//
// Preconditions:
// - maxReadBytes > 0.
// - maxRanges > 0.
// - maxParallel > 0.
func NewFDReader(fd int32, maxReadBytes uint64, maxRanges, maxParallel int) *FDReader {
	return NewLayeredFDReader([]int32{fd}, maxReadBytes, maxRanges, maxParallel)
}

// NewLayeredFDReader is like NewFDReader, but the returned FDReader provides
// all of the given files at the offsets defined by LayerOffset.
//
// Preconditions: As for NewFDReader, and len(fds) > 0.
func NewLayeredFDReader(fds []int32, maxReadBytes uint64, maxRanges, maxParallel int) *FDReader {
	if maxReadBytes <= 0 {
		panic("invalid maxReadBytes")
	}
	if maxRanges <= 0 {
		panic("invalid maxRanges")
	}
	if maxParallel <= 0 {
		panic("invalid maxParallel")
	}
	return &FDReader{
		files:        &LayerFiles{fds: fds},
		maxReadBytes: uint32(min(maxReadBytes, uint64(linux.MAX_RW_COUNT))),
		maxRanges:    uint32(min(maxRanges, hostfd.MaxReadWriteIov)),
		q:            aio.NewGoQueue(maxParallel),
		inflight:     make([]fdRead, maxParallel),
		cs:           make([]aio.Completion, 0, maxParallel),
	}
}

// Close implements AsyncReader.Close.
func (r *FDReader) Close() error {
	r.q.Destroy()
	return r.files.Close()
}

// LayerFiles implements LayerReader.LayerFiles.
func (r *FDReader) LayerFiles() (*LayerFiles, error) {
	l := &LayerFiles{}
	for _, fd := range r.files.fds {
		newFD, err := unix.Dup(int(fd))
		if err != nil {
			l.Close()
			return nil, err
		}
		l.fds = append(l.fds, int32(newFD))
	}
	return l, nil
}

// MaxReadBytes implements AsyncReader.MaxReadBytes.
func (r *FDReader) MaxReadBytes() uint64 {
	return uint64(r.maxReadBytes)
}

// MaxRanges implements AsyncReader.MaxRanges.
func (r *FDReader) MaxRanges() int {
	return int(r.maxRanges)
}

// MaxParallel implements AsyncReader.MaxParallel.
func (r *FDReader) MaxParallel() int {
	return len(r.inflight)
}

// AddRead implements AsyncReader.AddRead.
func (r *FDReader) AddRead(id int, off int64, _ DestinationFile, _ memmap.FileRange, dstMap []byte) {
	fd, fdOff := r.files.at(off)
	aio.Read(r.q, uint64(id), fd, fdOff, dstMap)
	r.inflight[id] = fdRead{
		off:   off,
		total: uint64(len(dstMap)),
		dst:   LocalClientMapping(dstMap),
	}
}

// AddReadv implements AsyncReader.AddReadv.
func (r *FDReader) AddReadv(id int, off int64, total uint64, _ DestinationFile, _ []memmap.FileRange, dstMaps []unix.Iovec) {
	fd, fdOff := r.files.at(off)
	aio.Readv(r.q, uint64(id), fd, fdOff, dstMaps)
	r.inflight[id] = fdRead{
		off:   off,
		total: total,
		dst:   LocalClientMappings(dstMaps),
	}
}

// Wait implements AsyncReader.Wait.
func (r *FDReader) Wait(cs []Completion, minCompletions int) ([]Completion, error) {
retry:
	numCompletions := 0
	aioCS, err := r.q.Wait(r.cs, minCompletions)
	for _, aioC := range aioCS {
		id := int(aioC.ID)
		inflight := &r.inflight[id]
		switch {
		case aioC.Result < 0:
			cs = append(cs, Completion{
				ID:  id,
				N:   inflight.done,
				Err: aioC.Err(),
			})
			numCompletions++
		case aioC.Result == 0:
			cs = append(cs, Completion{
				ID:  id,
				N:   inflight.done,
				Err: io.EOF,
			})
			numCompletions++
		default:
			n := uint64(aioC.Result)
			done := inflight.done + n
			if done == inflight.total {
				cs = append(cs, Completion{
					ID: id,
					N:  done,
				})
				numCompletions++
			} else {
				// Need to continue the read to get a full read or error.
				inflight.off += int64(n)
				inflight.done = done
				inflight.dst = inflight.dst.DropFirst(n)
				fd, fdOff := r.files.at(inflight.off)
				if inflight.dst.Mapping != nil {
					aio.Read(r.q, aioC.ID, fd, fdOff, inflight.dst.Mapping)
				} else {
					aio.Readv(r.q, aioC.ID, fd, fdOff, inflight.dst.Iovecs)
				}
				// Since r.q is an aio.GoQueue, aio.Read/Readv() =>
				// aio.GoQueue.Add() allows the enqueued read to execute
				// immediately, so we don't need to call r.q.Wait() again
				// unless we no longer have enough completions.
			}
		}
	}
	if numCompletions < minCompletions {
		minCompletions -= numCompletions
		goto retry
	}
	return cs, err
}
