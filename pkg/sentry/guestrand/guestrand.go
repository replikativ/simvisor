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

// Package guestrand provides the random numbers that applications in the
// sandbox can observe: getrandom(2), /dev/random and /dev/urandom, AT_RANDOM,
// address space layouts and the like.
//
// They come from the host unless the sandbox has a seed. With one, each thread
// has a stream of random numbers of its own, which is a function of the seed and
// of how the thread came to be, so threads that run at the same time do not
// change what others draw. This makes experiments repeatable. It must not be
// used for anything that needs secrets.
//
// Random numbers that the sentry needs for its own protection are not part of
// this and must come from pkg/rand.
package guestrand

import (
	"crypto/sha256"
	"encoding/binary"
	"io"
	"math/rand/v2"

	"gvisor.dev/gvisor/pkg/context"
	hostrand "gvisor.dev/gvisor/pkg/rand"
	"gvisor.dev/gvisor/pkg/sync"
)

type contextID int

// CtxReader is a Context.Value key for an io.Reader with random numbers for the
// application that the Context belongs to.
const CtxReader contextID = iota

// FromContext returns random numbers for the application that ctx belongs to.
// The Reader is for one use, such as one system call.
func FromContext(ctx context.Context) io.Reader {
	if v := ctx.Value(CtxReader); v != nil {
		return v.(io.Reader)
	}
	return hostrand.Reader
}

type key [sha256.Size]byte

func derive(what string, k key, more []byte) key {
	h := sha256.New()
	h.Write([]byte(what))
	h.Write(k[:])
	h.Write(more)
	return key(h.Sum(nil))
}

func number(n uint64) []byte { return binary.LittleEndian.AppendUint64(nil, n) }

// Stream is where the random numbers of a thread stand. It must not be used
// concurrently. The zero value is good for a thread that has no parent, or for
// all if there is no seed.
//
// +stateify savable
type Stream struct {
	key   []byte
	epoch uint64
	draws uint64
}

// Pool is what the random numbers of a sandbox depend on. The zero value has no
// seed.
//
// +stateify savable
type Pool struct {
	mu sync.Mutex `state:"nosave"`

	// key is a function of the seed and of all that was mixed in.
	//
	// +checklocks:mu
	key []byte

	// epoch counts the changes of key. It is 0 if there is no seed.
	//
	// +checklocks:mu
	epoch uint64

	// root is for everything that does not happen on behalf of a thread, such
	// as starting the first one of a container.
	//
	// +checklocks:mu
	root Stream
}

// toKey returns the key in b, or an empty one.
func toKey(b []byte) (k key) {
	copy(k[:], b)
	return k
}

// Seed makes the random numbers from now on a function of seed, and of what
// they were a function of before.
//
// +checklocksexclude:p.mu
func (p *Pool) Seed(seed string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.changeLocked("seed", []byte(seed))
}

// Mix is called with the bytes that applications write to /dev/random or
// /dev/urandom. If there is a seed, all numbers that are drawn afterwards depend
// on them. A program that was copied can use this to draw other numbers than
// other copies.
//
// +checklocksexclude:p.mu
func (p *Pool) Mix(b []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.epoch != 0 {
		p.changeLocked("mix", b)
	}
}

// +checklocks:p.mu
func (p *Pool) changeLocked(what string, b []byte) {
	k := derive(what, toKey(p.key), b)
	p.key = k[:]
	p.epoch++
}

// Reader returns the next random numbers of s, which belongs to thread id.
//
// +checklocksexclude:p.mu
func (p *Pool) Reader(s *Stream, id func() uint64) io.Reader {
	p.mu.Lock()
	k, epoch := toKey(p.key), p.epoch
	p.mu.Unlock()
	if epoch == 0 {
		return hostrand.Reader
	}
	return s.next(k, epoch, id)
}

// RootReader returns random numbers that do not belong to a thread.
//
// +checklocksexclude:p.mu
func (p *Pool) RootReader() io.Reader {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.epoch == 0 {
		return hostrand.Reader
	}
	return p.root.next(toKey(p.key), p.epoch, func() uint64 { return 0 })
}

func (s *Stream) next(pool key, epoch uint64, id func() uint64) io.Reader {
	if s.epoch != epoch {
		k := derive("stream", toKey(s.key), append(number(id()), pool[:]...))
		*s = Stream{key: k[:], epoch: epoch}
	}
	s.draws++
	return rand.NewChaCha8(derive("draw", toKey(s.key), number(s.draws)))
}

// NewStream returns a stream for a thread that is started by whoever r belongs to.
func NewStream(r io.Reader) Stream {
	var k key
	if _, err := io.ReadFull(r, k[:]); err != nil {
		panic("reading random numbers: " + err.Error())
	}
	return Stream{key: k[:]}
}
