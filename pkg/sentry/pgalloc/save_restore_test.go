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
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/memutil"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/state/stateio"
)

// openSaveTestFile returns a file in dir, or a memfd if dir is empty.
func openSaveTestFile(tb testing.TB, dir string) *os.File {
	tb.Helper()
	if dir == "" {
		fd, err := memutil.CreateMemFD("pgalloc-save-test", 0)
		if err != nil {
			tb.Fatalf("CreateMemFD: %v", err)
		}
		return os.NewFile(uintptr(fd), "pgalloc-save-test")
	}
	file, err := os.CreateTemp(dir, "pgalloc-save-test")
	if err != nil {
		tb.Fatalf("CreateTemp: %v", err)
	}
	return file
}

func newSaveTestMemoryFileWithOpts(t *testing.T, dir string, opts MemoryFileOpts) *MemoryFile {
	t.Helper()
	file := openSaveTestFile(t, dir)
	opts.DelayedEviction = DelayedEvictionDisabled
	opts.DisableMemoryAccounting = true
	f, err := NewMemoryFile(file, opts)
	if err != nil {
		file.Close()
		t.Fatalf("NewMemoryFile: %v", err)
	}
	t.Cleanup(f.Destroy)
	return f
}

// newSaveTestMemoryFile returns a MemoryFile backed by a file in dir, or by a
// memfd if dir is empty.
func newSaveTestMemoryFile(t *testing.T, dir string, diskBacked bool) *MemoryFile {
	t.Helper()
	return newSaveTestMemoryFileWithOpts(t, dir, MemoryFileOpts{DiskBackedFile: diskBacked})
}

func allocateSaveTestPages(t *testing.T, f *MemoryFile) memmap.FileRange {
	t.Helper()
	fr, err := f.Allocate(16*uint64(hostarch.PageSize), AllocOpts{Mode: AllocateUncommitted})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	t.Cleanup(func() { f.DecRef(fr) })
	return fr
}

// writeMappedPage writes b to byte 17 of the given page through f's mapping
// rather than with pwrite(2), so the page stays dirty in the page cache.
func writeMappedPage(f *MemoryFile, fr memmap.FileRange, page int, b byte) {
	start := fr.Start + uint64(page)*uint64(hostarch.PageSize)
	f.forEachMappingSlice(memmap.FileRange{Start: start, End: start + uint64(hostarch.PageSize)}, func(bs []byte) {
		bs[17] = b
	})
}

func pwritePage(t *testing.T, f *MemoryFile, fr memmap.FileRange, page int, b byte) {
	t.Helper()
	buf := make([]byte, hostarch.PageSize)
	buf[17] = b
	if _, err := unix.Pwrite(f.FD(), buf, int64(fr.Start)+int64(page*int(hostarch.PageSize))); err != nil {
		t.Fatalf("Pwrite page %d: %v", page, err)
	}
}

func TestHostFileDataSeeker(t *testing.T) {
	f := newSaveTestMemoryFile(t, "", true /* diskBacked */)
	fr := allocateSaveTestPages(t, f)
	pwritePage(t, f, fr, 2, 1)
	pwritePage(t, f, fr, 3, 1)
	pwritePage(t, f, fr, 9, 1)
	pwritePage(t, f, fr, 12, 0)
	page := func(n uint64) uint64 { return fr.Start + n*uint64(hostarch.PageSize) }
	d := f.newHostFileDataSeeker()
	if d == nil {
		t.Fatal("newHostFileDataSeeker returned nil for a disk-backed file on tmpfs")
	}
	for _, call := range []struct {
		off  uint64
		want memmap.FileRange
	}{
		{off: page(0), want: memmap.FileRange{page(2), page(4)}},
		{off: page(3), want: memmap.FileRange{page(3), page(4)}},
		{off: page(4), want: memmap.FileRange{page(9), page(10)}},
		{off: page(10), want: memmap.FileRange{page(12), page(13)}},
		{off: page(13), want: memmap.FileRange{f.TotalSize(), f.TotalSize()}},
		{off: page(15), want: memmap.FileRange{f.TotalSize(), f.TotalSize()}},
	} {
		got, err := d.dataAtOrAfter(call.off)
		if err != nil || got != call.want {
			t.Errorf("dataAtOrAfter(%#x): got (%v, %v), want (%v, nil)", call.off, got, err, call.want)
		}
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe: %v", err)
	}
	w.Close()
	pipeMemFile := &MemoryFile{
		file: r,
		opts: MemoryFileOpts{DiskBackedFile: true},
	}
	if d := pipeMemFile.newHostFileDataSeeker(); d != nil {
		t.Errorf("newHostFileDataSeeker returned %v for a disk-backed file on pipefs, want nil", d)
	}
	r.Close()
	if d := pipeMemFile.newHostFileDataSeeker(); d != nil {
		t.Errorf("newHostFileDataSeeker returned %v for a closed file, want nil", d)
	}

	noSeekMemFile := newSaveTestMemoryFileWithOpts(t, "", MemoryFileOpts{DisableSeekData: true})
	if d := noSeekMemFile.newHostFileDataSeeker(); d != nil {
		t.Errorf("newHostFileDataSeeker() = %v, want nil when DisableSeekData is true", d)
	}
	noSeekDiskMemFile := newSaveTestMemoryFileWithOpts(t, "", MemoryFileOpts{
		DiskBackedFile:  true,
		DisableSeekData: true,
	})
	if d := noSeekDiskMemFile.newHostFileDataSeeker(); d != nil {
		t.Errorf("newHostFileDataSeeker() = %v, want nil for disk-backed file when DisableSeekData is true", d)
	}
}

func TestUnaccountedUsage(t *testing.T) {
	f := newSaveTestMemoryFile(t, "", false)

	// Wait for the releaser goroutine to release a waste page and go to sleep
	// (it holds f.mu from clearing f.haveWaste until it waits), then set
	// f.haveWaste so that DecRef doesn't wake it to release later waste pages.
	fr, err := f.Allocate(uint64(hostarch.PageSize), AllocOpts{Mode: AllocateUncommitted})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	f.DecRef(fr)
	f.mu.Lock()
	for f.haveWaste {
		f.mu.Unlock()
		runtime.Gosched()
		f.mu.Lock()
	}
	f.haveWaste = true
	f.mu.Unlock()

	fr = allocateSaveTestPages(t, f)
	pwritePage(t, f, fr, 2, 1)
	pwritePage(t, f, fr, 3, 1)
	waste, err := f.Allocate(uint64(hostarch.PageSize), AllocOpts{Mode: AllocateUncommitted})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	pwritePage(t, f, waste, 0, 1)
	f.DecRef(waste)

	if got, err := f.UnaccountedUsage(); err != nil || got != 3*uint64(hostarch.PageSize) {
		t.Errorf("UnaccountedUsage before scan: got (%d, %v), want (%d, nil)", got, err, 3*hostarch.PageSize)
	}
	if err := f.UpdateUsage(nil); err != nil {
		t.Fatalf("UpdateUsage: %v", err)
	}
	// Scans count committed used pages, but skip waste pages.
	if got, err := f.UnaccountedUsage(); err != nil || got != uint64(hostarch.PageSize) {
		t.Errorf("UnaccountedUsage after scan: got (%d, %v), want (%d, nil)", got, err, hostarch.PageSize)
	}

	// If knownCommittedBytes exceeds TotalUsage (e.g. if the host reclaimed
	// pages), UnaccountedUsage clamps to 0.
	f.mu.Lock()
	f.knownCommittedBytes = 10 * uint64(hostarch.PageSize)
	f.mu.Unlock()
	if got, err := f.UnaccountedUsage(); err != nil || got != 0 {
		t.Errorf("UnaccountedUsage when total < known: got (%d, %v), want (0, nil)", got, err)
	}

	// If the backing file is closed, UnaccountedUsage returns an error.
	f.file.Close()
	if _, err := f.UnaccountedUsage(); err == nil {
		t.Errorf("UnaccountedUsage on closed file succeeded, want error")
	}
}

func TestSaveToPreservesContents(t *testing.T) {
	for _, tc := range []struct {
		name            string
		diskBacked      bool
		disableSeekData bool
		exclude         bool
		wantCommitted   uint64
	}{
		{name: "memfd", wantCommitted: 3 * uint64(hostarch.PageSize)},
		{name: "memfd_without_seek_data", disableSeekData: true, wantCommitted: 3 * uint64(hostarch.PageSize)},
		{name: "memfd excluding committed zero pages", exclude: true, wantCommitted: 2 * uint64(hostarch.PageSize)},
		{name: "disk-backed", diskBacked: true, wantCommitted: 3 * uint64(hostarch.PageSize)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dir string
			if tc.diskBacked {
				dir = t.TempDir()
			}
			f := newSaveTestMemoryFileWithOpts(t, dir, MemoryFileOpts{
				DiskBackedFile:  tc.diskBacked,
				DisableSeekData: tc.disableSeekData,
			})
			fr := allocateSaveTestPages(t, f)
			pwritePage(t, f, fr, 2, 1)
			pwritePage(t, f, fr, 13, 2)
			if err := f.SaveTo(context.Background(), io.Discard, &SaveOpts{}); err != nil {
				t.Fatalf("first SaveTo: %v", err)
			}
			pwritePage(t, f, fr, 9, 0)
			pwritePage(t, f, fr, 13, 0)
			writeMappedPage(f, fr, 5, 3)
			want := make([]byte, fr.Length())
			want[2*hostarch.PageSize+17] = 1
			want[5*hostarch.PageSize+17] = 3

			var checkpoint bytes.Buffer
			if err := f.SaveTo(context.Background(), &checkpoint, &SaveOpts{ExcludeCommittedZeroPages: tc.exclude}); err != nil {
				t.Fatalf("SaveTo: %v", err)
			}
			if got := f.knownCommittedBytes; got != tc.wantCommitted {
				t.Errorf("knownCommittedBytes: got %d, want %d", got, tc.wantCommitted)
			}

			restored := newSaveTestMemoryFile(t, dir, tc.diskBacked)
			if err := restored.LoadFrom(context.Background(), &checkpoint, &LoadOpts{}); err != nil {
				t.Fatalf("LoadFrom: %v", err)
			}
			t.Cleanup(func() { restored.DecRef(fr) })
			restored.forEachMappingSlice(fr, func(bs []byte) {
				if !bytes.Equal(bs, want) {
					t.Error("restored contents differ from saved contents")
				}
			})
		})
	}
}

func saveTestPageFiles(t *testing.T, f *MemoryFile, exclude bool) ([]byte, []byte) {
	t.Helper()
	var metadata bytes.Buffer
	var pages bytes.Buffer
	saveDone := make(chan error, 1)
	apfs, err := StartAsyncPagesFileSave(
		stateio.NewIOWriter(&pages, uint64(hostarch.PageSize), 1 /* maxRanges */, 2 /* maxParallel */),
		func(err error) { saveDone <- err },
	)
	if err != nil {
		t.Fatalf("StartAsyncPagesFileSave: %v", err)
	}
	saveErr := f.SaveTo(context.Background(), &metadata, &SaveOpts{
		ExcludeCommittedZeroPages: exclude,
		PagesFile:                 apfs,
	})
	apfs.MemoryFilesDone()
	asyncErr := <-saveDone
	if saveErr != nil {
		t.Fatalf("SaveTo: %v", saveErr)
	}
	if asyncErr != nil {
		t.Fatalf("asynchronous page save: %v", asyncErr)
	}
	if got, want := uint64(pages.Len()), f.knownCommittedBytes; got != want {
		t.Fatalf("pages file length is %d, want %d", got, want)
	}
	return metadata.Bytes(), pages.Bytes()
}

func TestAsyncSaveToPreservesContents(t *testing.T) {
	for _, tc := range []struct {
		name          string
		diskBacked    bool
		exclude       bool
		wantCommitted uint64
	}{
		{name: "memfd", wantCommitted: 2 * uint64(hostarch.PageSize)},
		{name: "memfd excluding committed zero pages", exclude: true, wantCommitted: uint64(hostarch.PageSize)},
		{name: "disk-backed", diskBacked: true, wantCommitted: 2 * uint64(hostarch.PageSize)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dir string
			if tc.diskBacked {
				dir = t.TempDir()
			}
			f := newSaveTestMemoryFile(t, dir, tc.diskBacked)
			fr := allocateSaveTestPages(t, f)
			pwritePage(t, f, fr, 2, 1)
			pwritePage(t, f, fr, 13, 2)

			saveTestPageFiles(t, f, false)
			pwritePage(t, f, fr, 9, 0)
			pwritePage(t, f, fr, 13, 0)
			want := make([]byte, fr.Length())
			want[2*hostarch.PageSize+17] = 1
			metadata, pages := saveTestPageFiles(t, f, tc.exclude)
			if got := f.knownCommittedBytes; got != tc.wantCommitted {
				t.Errorf("knownCommittedBytes: got %d, want %d", got, tc.wantCommitted)
			}

			restored := newSaveTestMemoryFile(t, dir, tc.diskBacked)
			loadDone := make(chan error, 1)
			apfl, err := StartAsyncPagesFileLoad(
				stateio.NewIOReader(bytes.NewReader(pages), uint64(hostarch.PageSize), 1 /* maxRanges */, 2 /* maxParallel */),
				func(err error) { loadDone <- err },
				nil,
				AsyncPagesFileLoadOpts{},
			)
			if err != nil {
				t.Fatalf("StartAsyncPagesFileLoad: %v", err)
			}
			loadErr := restored.LoadFrom(context.Background(), bytes.NewReader(metadata), &LoadOpts{PagesFile: apfl})
			apfl.MemoryFilesDone()
			asyncErr := <-loadDone
			if loadErr != nil {
				t.Fatalf("LoadFrom: %v", loadErr)
			}
			if asyncErr != nil {
				t.Fatalf("asynchronous page load: %v", asyncErr)
			}
			t.Cleanup(func() { restored.DecRef(fr) })
			restored.forEachMappingSlice(fr, func(bs []byte) {
				if !bytes.Equal(bs, want) {
					t.Error("restored contents differ from saved contents")
				}
			})
		})
	}
}

// TestSaveToExitAfterSaving checks that SaveTo leaves zero pages that are
// committed on the host in place only if the sentry exits after saving.
func TestSaveToExitAfterSaving(t *testing.T) {
	for _, tc := range []struct {
		name            string
		exitAfterSaving bool
		disableSeekData bool
		wantDecommitted bool
	}{
		{name: "resume", wantDecommitted: true},
		{name: "exit after saving", exitAfterSaving: true},
		{name: "exit_after_saving_without_seek_data", exitAfterSaving: true, disableSeekData: true, wantDecommitted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSaveTestMemoryFileWithOpts(t, "", MemoryFileOpts{DisableSeekData: tc.disableSeekData})
			fr := allocateSaveTestPages(t, f)
			pwritePage(t, f, fr, 2, 1)
			pwritePage(t, f, fr, 5, 0)
			if err := f.SaveTo(context.Background(), io.Discard, &SaveOpts{ExitAfterSaving: tc.exitAfterSaving}); err != nil {
				t.Fatalf("SaveTo: %v", err)
			}
			if got, want := f.knownCommittedBytes, uint64(hostarch.PageSize); got != want {
				t.Errorf("knownCommittedBytes: got %d, want %d", got, want)
			}
			off := int64(fr.Start) + 5*int64(hostarch.PageSize)
			data, err := unix.Seek(f.FD(), off, unix.SEEK_DATA)
			if err != nil && err != unix.ENXIO {
				t.Fatalf("lseek(SEEK_DATA): %v", err)
			}
			if decommitted := err == unix.ENXIO || data != off; decommitted != tc.wantDecommitted {
				t.Errorf("zero page decommitted: got %t, want %t", decommitted, tc.wantDecommitted)
			}
		})
	}
}

// BenchmarkSaveToCommittedZeroPages measures SaveTo for a 256 MiB MemoryFile
// whose pages are all committed, with one of every 16 pages nonzero.
func BenchmarkSaveToCommittedZeroPages(b *testing.B) {
	const size = 256 << 20
	for _, bc := range []struct {
		name            string
		exitAfterSaving bool
	}{
		{name: "resume"},
		{name: "exit-after-saving", exitAfterSaving: true},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.SetBytes(size)
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				fd, err := memutil.CreateMemFD("pgalloc-save-bench", 0)
				if err != nil {
					b.Fatalf("CreateMemFD: %v", err)
				}
				f, err := NewMemoryFile(os.NewFile(uintptr(fd), "pgalloc-save-bench"), MemoryFileOpts{
					DelayedEviction:         DelayedEvictionDisabled,
					DisableMemoryAccounting: true,
				})
				if err != nil {
					b.Fatalf("NewMemoryFile: %v", err)
				}
				fr, err := f.Allocate(size, AllocOpts{Mode: AllocateUncommitted})
				if err != nil {
					b.Fatalf("Allocate: %v", err)
				}
				page := 0
				f.forEachMappingSlice(fr, func(bs []byte) {
					for off := 0; off < len(bs); off += int(hostarch.PageSize) {
						if page%16 == 0 {
							bs[off] = 1
						} else {
							bs[off] = 0
						}
						page++
					}
				})
				b.StartTimer()
				if err := f.SaveTo(context.Background(), io.Discard, &SaveOpts{ExitAfterSaving: bc.exitAfterSaving}); err != nil {
					b.Fatalf("SaveTo: %v", err)
				}
				b.StopTimer()
				f.DecRef(fr)
				f.Destroy()
			}
		})
	}
}

// BenchmarkSaveToDiskBacked measures SaveTo for a 256 MiB disk-backed
// MemoryFile with 1% or all of its pages written through its mapping.
func BenchmarkSaveToDiskBacked(b *testing.B) {
	const size = 256 << 20
	pages := size / int(hostarch.PageSize)
	dir := b.TempDir()
	for _, bc := range []struct {
		file    string
		dir     string
		percent int
	}{
		{file: "memfd", percent: 1},
		{file: "memfd", percent: 100},
		{file: "tempdir", dir: dir, percent: 1},
		{file: "tempdir", dir: dir, percent: 100},
	} {
		b.Run(fmt.Sprintf("file=%s/written=%dpct", bc.file, bc.percent), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				file := openSaveTestFile(b, bc.dir)
				f, err := NewMemoryFile(file, MemoryFileOpts{
					DelayedEviction:         DelayedEvictionDisabled,
					DisableMemoryAccounting: true,
					DiskBackedFile:          true,
					DecommitOnDestroy:       true,
				})
				if err != nil {
					b.Fatalf("NewMemoryFile: %v", err)
				}
				fr, err := f.Allocate(size, AllocOpts{Mode: AllocateUncommitted})
				if err != nil {
					b.Fatalf("Allocate: %v", err)
				}
				for page := 0; page < pages; page += 100 / bc.percent {
					writeMappedPage(f, fr, page, 1)
				}
				b.StartTimer()
				if err := f.SaveTo(context.Background(), io.Discard, &SaveOpts{}); err != nil {
					b.Fatalf("SaveTo: %v", err)
				}
				b.StopTimer()
				f.DecRef(fr)
				f.Destroy()
			}
		})
	}
}

// shortPageBatch returns each set of queued reads together. If one is short,
// put it between the successful reads so that they straddle the error.
type shortPageBatch struct {
	stateio.AsyncReader
	queued int
	sizes  []uint64
}

func (r *shortPageBatch) AddRead(id int, off int64, file stateio.DestinationFile, fr memmap.FileRange, dst []byte) {
	r.queued++
	r.AsyncReader.AddRead(id, off, file, fr, dst)
}

func (r *shortPageBatch) AddReadv(id int, off int64, size uint64, file stateio.DestinationFile, frs []memmap.FileRange, dst []unix.Iovec) {
	r.queued++
	r.AsyncReader.AddReadv(id, off, size, file, frs, dst)
}

func (r *shortPageBatch) Wait(cs []stateio.Completion, _ int) ([]stateio.Completion, error) {
	cs, err := r.AsyncReader.Wait(cs, r.queued)
	r.queued = 0
	if len(cs) == 3 {
		for i, c := range cs {
			if c.Err != nil {
				cs[1], cs[i] = cs[i], cs[1]
				break
			}
		}
		r.sizes = []uint64{cs[0].N, cs[1].N, cs[2].N}
	}
	return cs, err
}

func TestAsyncLoadShortRead(t *testing.T) {
	page := uint64(hostarch.PageSize)
	src := newSaveTestMemoryFile(t, "", false)
	fr := allocateSaveTestPages(t, src)
	for i := range 3 {
		pwritePage(t, src, fr, i, 1)
	}
	meta, pages := saveTestPageFiles(t, src, false)
	reader := &shortPageBatch{AsyncReader: stateio.NewIOReader(bytes.NewReader(pages[:2*page+1]), page, 1, 3)}
	done := make(chan error, 1)
	loader, err := StartAsyncPagesFileLoad(reader, func(err error) { done <- err }, nil, AsyncPagesFileLoadOpts{})
	if err != nil {
		t.Fatal(err)
	}
	dst := newSaveTestMemoryFile(t, "", false)
	err = dst.LoadFrom(t.Context(), bytes.NewReader(meta), &LoadOpts{PagesFile: loader})
	loader.MemoryFilesDone()
	loadErr := <-done
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dst.DecRef(fr) })
	if got, want := loadErr, linuxerr.EIO; got != want {
		t.Fatalf("page loader: got %v, want %v", got, want)
	}
	if got, want := reader.sizes, []uint64{page, 1, page}; !slices.Equal(got, want) {
		t.Fatalf("page reads: got %v, want %v", got, want)
	}
	if !dst.HasUniqueRef(fr) {
		t.Error("page loader still holds a reference after reporting EIO")
	}
}

type blockingPageReader struct {
	stateio.AsyncReader
	started chan struct{}
	release chan struct{}
}

func (r *blockingPageReader) Wait(cs []stateio.Completion, minCompletions int) ([]stateio.Completion, error) {
	select {
	case r.started <- struct{}{}:
	default:
	}
	<-r.release
	return r.AsyncReader.Wait(cs, minCompletions)
}

func TestSharedBytesDiscountsAsyncLoadTempRef(t *testing.T) {
	page := uint64(hostarch.PageSize)
	src := newSaveTestMemoryFile(t, "", false)
	fr := allocateSaveTestPages(t, src)
	// Leave page 0 and pages 3..15 uncommitted so only pages 1..2 receive
	// background restore reads with temporary references.
	pwritePage(t, src, fr, 1, 1)
	pwritePage(t, src, fr, 2, 2)
	meta, pages := saveTestPageFiles(t, src, false)

	dst := newSaveTestMemoryFile(t, "", false)
	reader := &blockingPageReader{
		AsyncReader: stateio.NewIOReader(bytes.NewReader(pages), 2*page, 1, 1),
		started:     make(chan struct{}, 1),
		release:     make(chan struct{}),
	}
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			close(reader.release)
		}
	}

	done := make(chan error, 1)
	loader, err := StartAsyncPagesFileLoad(reader, func(err error) { done <- err }, nil, AsyncPagesFileLoadOpts{})
	if err != nil {
		t.Fatal(err)
	}
	loaderWaited := false
	t.Cleanup(func() {
		releaseOnce()
		loader.MemoryFilesDone()
		if !loaderWaited {
			<-done
		}
	})

	if err := dst.LoadFrom(t.Context(), bytes.NewReader(meta), &LoadOpts{PagesFile: loader}); err != nil {
		t.Fatal(err)
	}
	loader.MemoryFilesDone()
	t.Cleanup(func() { dst.DecRef(fr) })

	<-reader.started
	loadedFR := memmap.FileRange{Start: fr.Start + page, End: fr.Start + 3*page}
	if dst.HasUniqueRef(loadedFR) {
		t.Error("HasUniqueRef returned true while async page load holds temporary reference")
	}
	if shared, pss := dst.SharedBytes(fr); shared != 0 || pss != 0 {
		t.Errorf("SharedBytes with sole mapper and in-flight load: got (%d, %d), want (0, 0)", shared, pss)
	}

	// Build a single merged unfree segment [0, 4*page) with refs=2 straddling
	// asyncLoadTempRefs [page, 3*page): pages 0 and 3 have 2 real refs, while
	// pages 1..2 have 1 real ref plus the loader's temporary ref.
	page0FR := memmap.FileRange{Start: fr.Start, End: fr.Start + page}
	page3FR := memmap.FileRange{Start: fr.Start + 3*page, End: fr.Start + 4*page}
	dst.IncRef(page0FR, 0)
	dst.IncRef(page3FR, 0)
	page0Refs, page3Refs := 1, 1
	t.Cleanup(func() {
		for range page0Refs {
			dst.DecRef(page0FR)
		}
		for range page3Refs {
			dst.DecRef(page3FR)
		}
	})
	wantShared2 := 2 * page
	wantPSS2 := 2 * (page << PSSShift / 2)
	if shared, pss := dst.SharedBytes(fr); shared != wantShared2 || pss != wantPSS2 {
		t.Errorf("SharedBytes with merged refs=2 segment straddling tempRef: got (%d, %d), want (%d, %d)", shared, pss, wantShared2, wantPSS2)
	}

	// Raise [0, 4*page) to a single merged unfree segment with refs=3: pages 0
	// and 3 have 3 real refs, while pages 1..2 have 2 real refs plus tempRef.
	dst.IncRef(page0FR, 0)
	page0Refs++
	dst.IncRef(page3FR, 0)
	page3Refs++
	dst.IncRef(loadedFR, 0)
	loadedExtraRef := true
	t.Cleanup(func() {
		if loadedExtraRef {
			dst.DecRef(loadedFR)
		}
	})
	wantShared3 := 4 * page
	wantPSS3 := 2*(page<<PSSShift/3) + 2*(page<<PSSShift/2)
	if shared, pss := dst.SharedBytes(fr); shared != wantShared3 || pss != wantPSS3 {
		t.Errorf("SharedBytes with merged refs=3 segment straddling tempRef: got (%d, %d), want (%d, %d)", shared, pss, wantShared3, wantPSS3)
	}

	releaseOnce()
	loaderWaited = true
	if loadErr := <-done; loadErr != nil {
		t.Fatalf("async page load: %v", loadErr)
	}
	if shared, pss := dst.SharedBytes(fr); shared != wantShared3 || pss != wantPSS3 {
		t.Errorf("SharedBytes after load completed: got (%d, %d), want (%d, %d)", shared, pss, wantShared3, wantPSS3)
	}

	dst.DecRef(loadedFR)
	loadedExtraRef = false
	for range page0Refs {
		dst.DecRef(page0FR)
	}
	page0Refs = 0
	for range page3Refs {
		dst.DecRef(page3FR)
	}
	page3Refs = 0
	if !dst.HasUniqueRef(fr) {
		t.Error("HasUniqueRef returned false after dropping extra references and completing load")
	}
	if shared, pss := dst.SharedBytes(fr); shared != 0 || pss != 0 {
		t.Errorf("SharedBytes after dropping extra references: got (%d, %d), want (0, 0)", shared, pss)
	}
}

// TestIncrementalSave restores generations of memory files on demand from
// incremental checkpoints of each other, changes some pages of each, and
// checks that each has the expected contents and saves only pages it loaded.
func TestIncrementalSave(t *testing.T) {
	const (
		numPages    = 512
		generations = 12
	)
	pageSize := uint64(hostarch.PageSize)
	rng := rand.New(rand.NewSource(1))
	dir := t.TempDir()

	save := func(t *testing.T, f *MemoryFile, name string) []byte {
		t.Helper()
		file, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0644)
		if err != nil {
			t.Fatalf("OpenFile: %v", err)
		}
		done := make(chan error, 1)
		apfs, err := StartAsyncPagesFileSave(stateio.NewPagesFileFDWriterDefault(int32(dupTestFD(t, file))), func(err error) { done <- err })
		if err != nil {
			t.Fatalf("StartAsyncPagesFileSave: %v", err)
		}
		file.Close()
		var metadata bytes.Buffer
		saveErr := f.SaveTo(context.Background(), &metadata, &SaveOpts{
			ExcludeCommittedZeroPages: true,
			PagesFile:                 apfs,
			Incremental:               true,
			OwnLayer:                  uint64(f.LayerFiles().Len()),
		})
		apfs.MemoryFilesDone()
		if err := errors.Join(saveErr, <-done); err != nil {
			t.Fatalf("saving failed: %v", err)
		}
		return metadata.Bytes()
	}
	load := func(t *testing.T, metadata []byte, names []string) (*MemoryFile, error) {
		t.Helper()
		fds := make([]int32, 0, len(names))
		for _, name := range names {
			file, err := os.Open(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			fds = append(fds, int32(dupTestFD(t, file)))
			file.Close()
		}
		apfl, err := StartAsyncPagesFileLoad(stateio.NewLayeredPagesFileFDReaderDefault(fds, 1), func(error) {}, nil, AsyncPagesFileLoadOpts{OnDemand: true, Layers: uint64(len(fds))})
		if err != nil {
			t.Fatalf("StartAsyncPagesFileLoad: %v", err)
		}
		f := newSaveTestMemoryFile(t, "", false)
		err = f.LoadFrom(context.Background(), bytes.NewReader(metadata), &LoadOpts{PagesFile: apfl})
		apfl.MemoryFilesDone()
		return f, err
	}
	page := func(t *testing.T, f *MemoryFile, fr memmap.FileRange, i uint64) []byte {
		t.Helper()
		start := fr.Start + i*pageSize
		bs, err := f.MapInternal(memmap.FileRange{start, start + pageSize}, hostarch.ReadWrite)
		if err != nil {
			t.Fatalf("MapInternal: %v", err)
		}
		return bs.Head().ToSlice()
	}

	f := newSaveTestMemoryFile(t, "", false)
	fr, err := f.Allocate(numPages*pageSize, AllocOpts{Mode: AllocateUncommitted})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	contents := make([]byte, numPages)
	for i := range contents {
		contents[i] = byte(rng.Intn(4)) // 0 for some pages
		page(t, f, fr, uint64(i))[7] = contents[i]
	}
	names := []string{"0"}
	metadata := save(t, f, "0")
	f.DecRef(fr)

	for gen := 1; gen <= generations; gen++ {
		// Siblings must not affect each other, so continue from the last.
		var next []byte
		var nextContents []byte
		for sibling := 0; sibling < 3; sibling++ {
			f, err := load(t, metadata, names)
			if err != nil {
				t.Fatalf("generation %d: %v", gen, err)
			}
			want := bytes.Clone(contents)
			changed := make(map[uint64]struct{})
			for n := 0; n < 20; n++ {
				i := uint64(rng.Intn(numPages))
				p := page(t, f, fr, i)
				if p[7] != want[i] {
					t.Fatalf("generation %d: page %d: got %d, want %d", gen, i, p[7], want[i])
				}
				if n%2 == 0 {
					want[i] = byte(rng.Intn(4))
					p[7] = want[i]
					changed[i] = struct{}{}
				}
			}
			i := uint64(rng.Intn(numPages))
			if err := f.Decommit(memmap.FileRange{fr.Start + i*pageSize, fr.Start + (i+1)*pageSize}); err != nil {
				t.Fatal(err)
			}
			want[i] = 0
			name := fmt.Sprintf("%d-%d", gen, sibling)
			next, nextContents = save(t, f, name), want
			info, err := os.Stat(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("Stat: %v", err)
			}
			if got, limit := uint64(info.Size()), uint64(len(changed))*pageSize; got > limit {
				t.Errorf("generation %d: wrote %d bytes, want at most %d", gen, got, limit)
			}
			// The memory file is unchanged by saving.
			for i := range want {
				if got := page(t, f, fr, uint64(i))[7]; got != want[i] {
					t.Fatalf("generation %d after saving: page %d: got %d, want %d", gen, i, got, want[i])
				}
			}
			f.DecRef(fr)
		}
		names = append(names, fmt.Sprintf("%d-2", gen))
		metadata, contents = next, nextContents
	}

	if _, err := load(t, metadata, names[1:]); err == nil {
		t.Error("loading succeeded without one of the pages files")
	}
	swapped := slices.Clone(names)
	swapped[2], swapped[3] = swapped[3], swapped[2]
	if _, err := load(t, metadata, swapped); err == nil {
		t.Error("loading succeeded with pages files in the wrong order")
	}
	sibling := slices.Clone(names)
	sibling[3] = "3-0"
	if _, err := load(t, metadata, sibling); err == nil {
		t.Error("loading succeeded with a pages file of another checkpoint")
	}
	for _, i := range []int{len(names) - 1, 0} {
		if err := os.Truncate(filepath.Join(dir, names[i]), int64(pageSize)); err != nil {
			t.Fatalf("Truncate: %v", err)
		}
		if _, err := load(t, metadata, names); err == nil {
			t.Errorf("loading succeeded although pages file %d is not complete", i)
		}
	}
}

// TestOnDemandLoadCompletes checks that loading on demand ends once all pages
// have been loaded or released.
func TestOnDemandLoadCompletes(t *testing.T) {
	src := newSaveTestMemoryFile(t, "", false)
	fr := allocateSaveTestPages(t, src)
	for i := range 3 {
		pwritePage(t, src, fr, i, 1)
	}
	meta, pages := saveTestPageFiles(t, src, false)
	for _, loadFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("loadFirst=%t", loadFirst), func(t *testing.T) {
			done := make(chan error, 1)
			loader, err := StartAsyncPagesFileLoad(stateio.NewIOReader(bytes.NewReader(pages), 1<<20, 1, 1), func(err error) { done <- err }, nil, AsyncPagesFileLoadOpts{OnDemand: true})
			if err != nil {
				t.Fatal(err)
			}
			dst := newSaveTestMemoryFile(t, "", false)
			mfDone := make(chan error, 1)
			if err := dst.LoadFrom(t.Context(), bytes.NewReader(meta), &LoadOpts{PagesFile: loader, DoneCallback: func(err error) { mfDone <- err }}); err != nil {
				t.Fatal(err)
			}
			loader.MemoryFilesDone()
			if loadFirst {
				page := memmap.FileRange{fr.Start, fr.Start + uint64(hostarch.PageSize)}
				if _, err := dst.MapInternal(page, hostarch.Read); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-done:
				t.Fatal("loading completed although pages are missing")
			case <-time.After(50 * time.Millisecond):
			}
			dst.DecRef(fr)
			for _, c := range []chan error{mfDone, done} {
				select {
				case err := <-c:
					if err != nil {
						t.Errorf("loading failed: %v", err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("loading did not complete after all pages were released")
				}
			}
			if dst.IsAsyncLoading() {
				t.Error("MemoryFile is still loading")
			}
			var loaded, waits uint64
			if loadFirst {
				loaded, waits = uint64(hostarch.PageSize), 1
			}
			if got := dst.RestoreStats(); got == nil || got["loaded_bytes"] != loaded || got["waits"] != waits {
				t.Errorf("retired counters = %v, want %d loaded bytes and %d waits", got, loaded, waits)
			}
		})
	}
}

// TestSaveRebase saves a memory file that stays in use several times, each
// time continuing from the last checkpoint, and checks that every checkpoint
// has the contents of its time and only the pages that changed before it.
func TestSaveRebase(t *testing.T) {
	const (
		numPages    = 512
		generations = 10
	)
	pageSize := uint64(hostarch.PageSize)
	rng := rand.New(rand.NewSource(2))
	dir := t.TempDir()
	open := func(gen int) int32 {
		t.Helper()
		file, err := os.OpenFile(filepath.Join(dir, fmt.Sprint(gen)), os.O_CREATE|os.O_RDWR, 0644)
		if err != nil {
			t.Fatalf("OpenFile: %v", err)
		}
		defer file.Close()
		return int32(dupTestFD(t, file))
	}
	f := newSaveTestMemoryFile(t, "", false)
	fr, err := f.Allocate(numPages*pageSize, AllocOpts{Mode: AllocateUncommitted})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	// Pages in the first half announce writes to them, others do not.
	tracked := memmap.FileRange{fr.Start, fr.Start + fr.Length()/2}
	page := func(f *MemoryFile, i uint64) []byte {
		t.Helper()
		start := fr.Start + i*pageSize
		bs, err := f.MapInternal(memmap.FileRange{start, start + pageSize}, hostarch.ReadWrite)
		if err != nil {
			t.Fatalf("MapInternal: %v", err)
		}
		return bs.Head().ToSlice()
	}
	want := make([]byte, numPages)
	for i := range want {
		want[i] = byte(rng.Intn(4)) // 0 for some pages
		page(f, uint64(i))[7] = want[i]
	}
	changes := numPages
	for gen := 0; gen < generations; gen++ {
		fdw := stateio.NewPagesFileFDWriterDefault(open(gen))
		done := make(chan error, 1)
		apfs, err := StartAsyncPagesFileSave(fdw, func(err error) { done <- err })
		if err != nil {
			t.Fatalf("StartAsyncPagesFileSave: %v", err)
		}
		var metadata bytes.Buffer
		files := f.LayerFiles()
		saveErr := f.SaveTo(context.Background(), &metadata, &SaveOpts{
			ExcludeCommittedZeroPages: true,
			PagesFile:                 apfs,
			Incremental:               true,
			Rebase:                    true,
			OwnLayer:                  uint64(files.Len()),
		})
		apfs.MemoryFilesDone()
		if err := errors.Join(saveErr, <-done); err != nil {
			t.Fatalf("saving failed: %v", err)
		}
		f.ContinueFromSave(files.With(open(gen)))
		f.MarkUnchanged(tracked)
		info, err := os.Stat(filepath.Join(dir, fmt.Sprint(gen)))
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if got, limit := uint64(info.Size()), uint64(changes)*pageSize; got > limit {
			t.Errorf("generation %d: wrote %d bytes, want at most %d", gen, got, limit)
		}

		var fds []int32
		for i := 0; i <= gen; i++ {
			fds = append(fds, open(i))
		}
		apfl, err := StartAsyncPagesFileLoad(stateio.NewLayeredPagesFileFDReaderDefault(fds, 1), func(error) {}, nil, AsyncPagesFileLoadOpts{OnDemand: true, Layers: uint64(len(fds))})
		if err != nil {
			t.Fatalf("StartAsyncPagesFileLoad: %v", err)
		}
		restored := newSaveTestMemoryFile(t, "", false)
		if err := restored.LoadFrom(context.Background(), &metadata, &LoadOpts{PagesFile: apfl}); err != nil {
			t.Fatalf("LoadFrom: %v", err)
		}
		apfl.MemoryFilesDone()
		for i := range want {
			if got := page(restored, uint64(i))[7]; got != want[i] {
				t.Fatalf("generation %d: page %d: got %d, want %d", gen, i, got, want[i])
			}
		}

		changes = 0
		for n := 0; n < 20; n++ {
			i := uint64(rng.Intn(numPages))
			pfr := memmap.FileRange{fr.Start + i*pageSize, fr.Start + (i+1)*pageSize}
			if n%5 == 0 {
				if err := f.Decommit(pfr); err != nil {
					t.Fatal(err)
				}
				want[i] = 0
				continue
			}
			if tracked.IsSupersetOf(pfr) && !f.OwnForWrite(pfr) {
				t.Fatalf("page %d has other references", i)
			}
			want[i] = byte(rng.Intn(4))
			page(f, i)[7] = want[i]
			changes++
		}
	}

	// Pages that are allocated again are not mistaken for unchanged ones.
	f.DecRef(fr)
	f.mu.Lock()
	f.unchanged.add(fr)
	f.mu.Unlock()
	again, err := f.Allocate(fr.Length(), AllocOpts{Mode: AllocateUncommitted})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	f.mu.Lock()
	f.unchanged.split(again, func(part memmap.FileRange, in bool) {
		if in {
			t.Errorf("%v is marked as unchanged after allocation", part)
		}
	})
	f.mu.Unlock()
}

func TestPageSet(t *testing.T) {
	const numPages = 300
	rng := rand.New(rand.NewSource(3))
	var s pageSet
	want := make([]bool, numPages)
	for n := 0; n < 2000; n++ {
		a, b := rng.Intn(numPages), rng.Intn(numPages)
		if a > b {
			a, b = b, a
		}
		fr := memmap.FileRange{uint64(a) * uint64(hostarch.PageSize), uint64(b) * uint64(hostarch.PageSize)}
		add := rng.Intn(2) == 0
		if add {
			s.add(fr)
		} else {
			s.remove(fr)
		}
		for i := a; i < b; i++ {
			want[i] = add
		}
		next := uint64(0)
		s.split(memmap.FileRange{0, numPages * uint64(hostarch.PageSize)}, func(part memmap.FileRange, in bool) {
			if part.Start != next || part.Length() == 0 {
				t.Fatalf("got part %v, want one that starts at %#x", part, next)
			}
			next = part.End
			for i := part.Start / uint64(hostarch.PageSize); i < part.End/uint64(hostarch.PageSize); i++ {
				if want[i] != in {
					t.Fatalf("page %d: got %t, want %t", i, in, want[i])
				}
			}
		})
		if next != numPages*uint64(hostarch.PageSize) {
			t.Fatalf("parts end at %#x", next)
		}
	}
}

func dupTestFD(t *testing.T, file *os.File) int {
	t.Helper()
	fd, err := unix.Dup(int(file.Fd()))
	if err != nil {
		t.Fatalf("Dup: %v", err)
	}
	return fd
}

type testViewSpace struct {
	mapped, unmapped   []hostarch.AddrRange
	failMap, failUnmap bool
}

func (s *testViewSpace) MapCheckpointView(a hostarch.Addr, _ memmap.File, fr memmap.FileRange) error {
	if s.failMap {
		return linuxerr.ENOMEM
	}
	s.mapped = append(s.mapped, a.MustToRange(fr.Length()))
	return nil
}

func (s *testViewSpace) TryUnmap(ar hostarch.AddrRange) bool {
	if s.failUnmap {
		return false
	}
	s.unmapped = append(s.unmapped, ar)
	return true
}

func TestSharedView(t *testing.T) {
	var f MemoryFile
	if got := f.RestoreStats(); got != nil {
		t.Fatalf("stats without restore = %v", got)
	}
	ps := uint64(hostarch.PageSize)
	fr := memmap.FileRange{Start: 0, End: 4 * ps}
	ar := hostarch.Addr(16 * ps).MustToRange(fr.Length())
	var files *stateio.LayerFiles
	pf := &AsyncPagesFileLoad{onDemand: true, sharedViews: true, layerFiles: files.With(-1)}
	amfl := &asyncMemoryFileLoad{f: &f, pf: pf}
	pf.mu.Lock()
	amfl.unloaded.InsertRange(fr, aplUnloadedInfo{})
	pf.mu.Unlock()
	f.asyncPageLoad.Store(amfl)
	a, b := &testViewSpace{failMap: true}, &testViewSpace{}
	if f.TrySharedView(a, ar, fr, ar.Start) {
		t.Fatal("mapping error treated as success")
	}
	a.failMap = false
	if !f.TrySharedView(a, ar, fr, ar.Start) || !f.TrySharedView(b, ar, fr, ar.Start) {
		t.Fatal("unable to establish both aliases")
	}
	if f.TrySharedView(a, ar, fr, ar.Start) {
		t.Fatal("duplicate registration")
	}
	// Unmapping the middle drops the entire temporary view. Both
	// surviving ranges may fault back through the original PMA.
	hole := (ar.Start + hostarch.Addr(ps)).MustToRange(ps)
	whole := f.SharedUnmapRange(a, hole)
	if whole != ar {
		t.Fatalf("expanded unmap = %v, want %v", whole, ar)
	}
	f.ForgetSharedViews(a, whole)
	first := memmap.FileRange{Start: 0, End: ps}
	b.failUnmap = true
	if _, err := f.DataFD(first); !linuxerr.Equals(linuxerr.ENOMEM, err) {
		t.Fatalf("DataFD on failed revoke: %v", err)
	}
	if _, err := f.MapInternal(first, hostarch.Write); !linuxerr.Equals(linuxerr.ENOMEM, err) {
		t.Fatalf("MapInternal on failed revoke: %v", err)
	}
	if got := f.RestoreStats(); got["views"] != 2 || got["view_bytes"] != 2*fr.Length() || got["revoked_views"] != 0 || got["revocation_failures"] != 2 {
		t.Fatalf("stats after unmap and failed revocations = %v", got)
	}
	b.failUnmap = false
	pf.mu.Lock()
	defer pf.mu.Unlock()
	if len(amfl.unloaded.FirstSegment().ValuePtr().waiters) != 0 {
		t.Fatal("queued a load after failed revoke")
	}
	if !amfl.revokeViewsLocked(first) || len(b.unmapped) != 1 || b.unmapped[0] != ar || len(a.unmapped) != 0 || amfl.viewCount != 0 {
		t.Fatalf("first page invalidation a=%v b=%v", a.unmapped, b.unmapped)
	}
	if amfl.stats.revoked != 1 {
		t.Errorf("revoked %d views, want 1", amfl.stats.revoked)
	}
}

func TestSharedViewLifecycle(t *testing.T) {
	var f MemoryFile
	var files *stateio.LayerFiles
	pf := &AsyncPagesFileLoad{onDemand: true, sharedViews: true, layerFiles: files.With(-1)}
	amfl := &asyncMemoryFileLoad{f: &f, pf: pf}
	f.asyncPageLoad.Store(amfl)
	fr := memmap.FileRange{Start: 0, End: uint64(hostarch.PageSize)}
	ar := hostarch.Addr(0).MustToRange(fr.Length())
	as := &testViewSpace{}
	install := func() bool { return f.TrySharedView(as, ar, fr, ar.Start) }
	if install() {
		t.Fatal("mapped a resident page")
	}
	pf.mu.Lock()
	amfl.unloaded.InsertRange(fr, aplUnloadedInfo{waiters: []*aplWaiter{{}}})
	pf.mu.Unlock()
	if install() {
		t.Fatal("mapped a queued page")
	}
	pf.mu.Lock()
	ul := amfl.unloaded.FirstSegment().ValuePtr()
	ul.waiters = nil
	ul.started = true
	pf.mu.Unlock()
	if install() {
		t.Fatal("mapped an in-flight page")
	}
	pf.mu.Lock()
	ul.started = false
	pf.mu.Unlock()
	if !install() {
		t.Fatal("failed to map an unloaded page")
	}
	f.ForgetSharedViews(as, hostarch.AddrRange{})
	pf.mu.Lock()
	defer pf.mu.Unlock()
	if !amfl.revokeViewsLocked(fr) || len(as.unmapped) != 0 {
		t.Fatal("unmapped a released address space")
	}
}

func viewFixture() (*MemoryFile, *asyncMemoryFileLoad, memmap.FileRange) {
	var f MemoryFile
	var files *stateio.LayerFiles
	pf := &AsyncPagesFileLoad{onDemand: true, sharedViews: true, layerFiles: files.With(-1)}
	a := &asyncMemoryFileLoad{f: &f, pf: pf}
	fr := memmap.FileRange{Start: 0, End: 4 * uint64(hostarch.PageSize)}
	pf.mu.Lock()
	a.unloaded.InsertRange(fr, aplUnloadedInfo{})
	pf.mu.Unlock()
	f.asyncPageLoad.Store(a)
	return &f, a, fr
}

func TestSharedViewLimit(t *testing.T) {
	f, a, fr := viewFixture()
	as := &testViewSpace{}
	for i := 0; i < maxSharedViews; i++ {
		ar := hostarch.Addr(uint64(i) * fr.Length()).MustToRange(fr.Length())
		if !f.TrySharedView(as, ar, fr, ar.Start) {
			t.Fatalf("view %d rejected", i)
		}
	}
	next := hostarch.Addr(maxSharedViews * fr.Length()).MustToRange(fr.Length())
	if f.TrySharedView(as, next, fr, next.Start) {
		t.Fatal("accepted view past limit")
	}
	for i := 0; i < 32; i++ {
		old := as.mapped[i]
		hole := (old.Start + hostarch.Addr(hostarch.PageSize)).MustToRange(uint64(hostarch.PageSize))
		if got := f.SharedUnmapRange(as, hole); got != old {
			t.Fatalf("unmap=%v want %v", got, old)
		}
		f.ForgetSharedViews(as, old)
		if !f.TrySharedView(as, old, fr, old.Start) {
			t.Fatal("capacity was not returned")
		}
	}
	if a.viewCount != maxSharedViews || len(a.views[as].ranges) != maxSharedViews {
		t.Fatal("fragmentation changed capacity")
	}
}

type pressureViewSpace struct {
	testViewSpace
	want hostarch.AddrRange
}

func (s *pressureViewSpace) TryUnmap(ar hostarch.AddrRange) bool {
	s.unmapped = append(s.unmapped, ar)
	return ar == s.want
}

func TestReaderPressure(t *testing.T) {
	f, a, fr := viewFixture()
	as := &pressureViewSpace{want: hostarch.Addr(0).MustToRange(fr.Length())}
	ps := uint64(hostarch.PageSize)
	for i := uint64(0); i < 4; i++ {
		ar := hostarch.Addr(i * ps).MustToRange(ps)
		if !f.TrySharedView(as, ar, memmap.FileRange{Start: i * ps, End: (i + 1) * ps}, ar.Start) {
			t.Fatal("map failed")
		}
	}
	a.pf.mu.Lock()
	defer a.pf.mu.Unlock()
	if !a.revokeViewsLocked(memmap.FileRange{Start: ps, End: ps * 2}) || a.viewCount != 0 || len(as.unmapped) != 2 || as.unmapped[1] != as.want {
		t.Fatalf("pressure recovery in alias: %v", as.unmapped)
	}
}

type stalledViewSpace struct {
	testViewSpace
	mapping, mappedOK, unmapping, unmappedOK chan struct{}
}

func (s *stalledViewSpace) MapCheckpointView(hostarch.Addr, memmap.File, memmap.FileRange) error {
	close(s.mapping)
	<-s.mappedOK
	return nil
}
func (s *stalledViewSpace) TryUnmap(hostarch.AddrRange) bool {
	close(s.unmapping)
	<-s.unmappedOK
	return true
}

// A delayed platform must not monopolize the loader. The writer must
// wait for publication, and release must wait for a pending revocation.
func TestSharedViewHandoff(t *testing.T) {
	synctest.Test(t, testSharedViewHandoff)
}

func testSharedViewHandoff(t *testing.T) {
	f, a, fr := viewFixture()
	s := &stalledViewSpace{mapping: make(chan struct{}), mappedOK: make(chan struct{}), unmapping: make(chan struct{}), unmappedOK: make(chan struct{})}
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out")
		}
	}
	probe := func() {
		done := make(chan struct{})
		go func() {
			if err := a.awaitLoad(memmap.FileRange{Start: fr.End, End: 2 * fr.End}); err != nil {
				t.Errorf("resident demand: %v", err)
			}
			close(done)
		}()
		wait(done)
	}
	mapped := make(chan struct{})
	go func() {
		if !f.TrySharedView(s, hostarch.Addr(0).MustToRange(fr.Length()), fr, 0) {
			t.Error("failed to map")
		}
		close(mapped)
	}()
	wait(s.mapping)
	probe()
	revoked := make(chan struct{})
	go func() {
		a.pf.mu.Lock()
		if !a.revokeViewsLocked(fr) {
			t.Error("failed to revoke")
		}
		a.pf.mu.Unlock()
		close(revoked)
	}()
	synctest.Wait()
	probe()
	select {
	case <-s.unmapping:
		t.Fatal("premature unmap")
	default:
	}
	close(s.mappedOK)
	wait(mapped)
	wait(s.unmapping)
	released := make(chan struct{})
	go func() { f.ForgetSharedViews(s, hostarch.AddrRange{}); close(released) }()
	// Wait until release has either returned or blocked on the platform
	// reservation. A concurrent probe alone does not establish this.
	synctest.Wait()
	probe()
	select {
	case <-released:
		t.Fatal("released during unmap")
	default:
	}
	close(s.unmappedOK)
	wait(revoked)
	wait(released)
}

// A loader that terminates during an unlocked platform operation cannot
// accept a new waiter, even if the unmap succeeds.
func TestSharedViewLoaderFailure(t *testing.T) {
	f, a, fr := viewFixture()
	// Keep fr unloaded so an access above it must consult the loader.
	resident := memmap.FileRange{Start: fr.End, End: 2 * fr.End}
	if err := f.AwaitLoad(resident); err != nil {
		t.Fatalf("resident range before unrelated load failure: %v", err)
	}
	s := &stalledViewSpace{mapping: make(chan struct{}), mappedOK: make(chan struct{}), unmapping: make(chan struct{}), unmappedOK: make(chan struct{})}
	close(s.mappedOK)
	if !f.TrySharedView(s, hostarch.Addr(0).MustToRange(fr.Length()), fr, 0) {
		t.Fatal("map failed")
	}
	done := make(chan error, 1)
	go func() { _, err := f.DataFD(fr); done <- err }()
	select {
	case <-s.unmapping:
	case <-time.After(5 * time.Second):
		t.Fatal("unmap not started")
	}
	a.pf.mu.Lock()
	a.pf.errVal.Store(linuxerr.EIO)
	a.pf.mu.Unlock()
	close(s.unmappedOK)
	select {
	case err := <-done:
		if !linuxerr.Equals(linuxerr.EIO, err) {
			t.Fatalf("load error=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued after failure")
	}
	// The error is already published here. A later access to an
	// already resident page (e.g. zeroing a preloaded partial page
	// during truncate) must still succeed.
	if err := f.AwaitLoad(resident); err != nil {
		t.Fatalf("resident range after unrelated load failure: %v", err)
	}
}

func TestDecommitBlockedView(t *testing.T) {
	f, a, fr := viewFixture()
	as := &testViewSpace{failUnmap: true}
	if !f.TrySharedView(as, hostarch.Addr(0).MustToRange(fr.Length()), fr, 0) {
		t.Fatal("map failed")
	}
	if err := f.Decommit(fr); !linuxerr.Equals(linuxerr.ENOMEM, err) {
		t.Fatalf("Decommit: got %v, want ENOMEM", err)
	}
	a.pf.mu.Lock()
	defer a.pf.mu.Unlock()
	if a.viewCount != 1 || a.unloaded.SpanRange(fr) != fr.Length() {
		t.Fatal("failed decommit lost the view or its backing")
	}
}

func TestSharedViewsDisabled(t *testing.T) {
	f, a, fr := viewFixture()
	a.pf.sharedViews = false
	if f.SharedViewsEnabled() || f.TrySharedView(&testViewSpace{}, hostarch.Addr(0).MustToRange(fr.Length()), fr, 0) {
		t.Fatal("view available with feature disabled")
	}
}

func TestSharedViewSpans(t *testing.T) {
	f, a, fr := viewFixture()
	as := &testViewSpace{}
	ps := uint64(hostarch.PageSize)
	// Leave a gap at page 3. Page 1 maps unrelated data.
	for _, i := range []uint64{5, 2, 4, 1, 0, 6} {
		ar := hostarch.Addr(i * ps).MustToRange(ps)
		off := uint64(0)
		if i == 1 {
			off = ps
		}
		if !f.TrySharedView(as, ar, memmap.FileRange{Start: off, End: off + ps}, ar.Start) {
			t.Fatal("map failed")
		}
	}
	gap := hostarch.Addr(3 * ps).MustToRange(ps)
	if got := f.SharedUnmapRange(as, gap); got != gap {
		t.Fatalf("expanded gap: %v", got)
	}
	f.ForgetSharedViews(as, gap)
	f.ForgetSharedViews(as, hostarch.Addr(6*ps).MustToRange(ps))
	a.pf.mu.Lock()
	defer a.pf.mu.Unlock()
	if !a.revokeViewsLocked(memmap.FileRange{Start: fr.Start, End: ps}) {
		t.Fatal("revoke failed")
	}
	want := []hostarch.AddrRange{hostarch.Addr(0).MustToRange(ps), hostarch.Addr(2 * ps).MustToRange(ps), hostarch.Addr(4 * ps).MustToRange(2 * ps)}
	if !slices.Equal(as.unmapped, want) || a.viewCount != 1 || a.views[as].ranges[0].ar.Start != hostarch.Addr(ps) {
		t.Fatalf("unmapped %v, want %v with only page 1 retained", as.unmapped, want)
	}
}

func TestSharedViewGrowingTranslation(t *testing.T) {
	f, a, fr := viewFixture()
	as := &testViewSpace{}
	ps := uint64(hostarch.PageSize)
	base := hostarch.Addr(12 * ps)
	for _, i := range []uint64{0, 3} {
		start := base + hostarch.Addr(i*ps)
		if !f.TrySharedView(as, start.MustToRange(ps), memmap.FileRange{Start: i * ps, End: (i + 1) * ps}, start) {
			t.Fatal("map failed")
		}
	}
	if !f.TrySharedView(as, base.MustToRange(fr.Length()), fr, base+hostarch.Addr(ps)) {
		t.Fatal("expanded mapping rejected")
	}
	want := layerView{ar: (base + hostarch.Addr(ps)).MustToRange(2 * ps), fr: memmap.FileRange{Start: ps, End: 3 * ps}}
	if got := a.views[as].ranges[1]; got != want || as.mapped[2] != want.ar {
		t.Fatalf("gap view %+v want %+v", got, want)
	}
}
