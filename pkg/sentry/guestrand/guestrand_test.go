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

package guestrand

import (
	"bytes"
	"io"
	"testing"
)

func thread(n uint64) func() uint64 { return func() uint64 { return n } }

func draw(t *testing.T, r io.Reader) string {
	t.Helper()
	b := make([]byte, 100)
	// In pieces, which must not matter.
	if _, err := io.ReadFull(r, b[:13]); err != nil {
		t.Fatalf("reading: %v", err)
	}
	if _, err := io.ReadFull(r, b[13:]); err != nil {
		t.Fatalf("reading: %v", err)
	}
	return string(b)
}

func seeded(seed string) *Pool {
	p := &Pool{}
	p.Seed(seed)
	return p
}

func TestSeed(t *testing.T) {
	var a, b, c Stream
	x := draw(t, seeded("1").Reader(&a, thread(1)))
	if y := draw(t, seeded("1").Reader(&b, thread(1))); x != y {
		t.Errorf("streams with the same seed differ")
	}
	if y := draw(t, seeded("2").Reader(&c, thread(1))); x == y {
		t.Errorf("streams with different seeds agree")
	}
	if x == draw(t, seeded("1").RootReader()) {
		t.Errorf("a thread and the root agree")
	}
}

func TestNotSeeded(t *testing.T) {
	var p Pool
	var s Stream
	p.Mix([]byte("x"))
	if draw(t, p.Reader(&s, thread(1))) == draw(t, p.Reader(&s, thread(1))) || s.key != nil {
		t.Errorf("numbers without a seed do not come from the host")
	}
}

// Threads that run at the same time do not change what the others draw.
func TestThreadsAreIndependent(t *testing.T) {
	run := func(swap bool) (string, string) {
		p := seeded("1")
		var parent Stream
		a := NewStream(p.Reader(&parent, thread(1)))
		b := NewStream(p.Reader(&parent, thread(1)))
		if swap {
			y := draw(t, p.Reader(&b, thread(3)))
			return draw(t, p.Reader(&a, thread(2))), y
		}
		return draw(t, p.Reader(&a, thread(2))), draw(t, p.Reader(&b, thread(3)))
	}
	a1, b1 := run(false)
	a2, b2 := run(true)
	if a1 != a2 || b1 != b2 {
		t.Errorf("the order of two threads matters")
	}
	if a1 == b1 {
		t.Errorf("two threads draw the same numbers")
	}
}

func TestMix(t *testing.T) {
	run := func(written string) string {
		p := seeded("1")
		var s Stream
		draw(t, p.Reader(&s, thread(1)))
		p.Mix([]byte(written))
		return draw(t, p.Reader(&s, thread(1)))
	}
	if run("a") != run("a") {
		t.Errorf("the same bytes give different numbers")
	}
	if run("a") == run("b") {
		t.Errorf("written bytes do not matter")
	}
}

// Threads that existed before there was a seed have streams of their own.
func TestSeedLater(t *testing.T) {
	p := seeded("1")
	var a, b Stream
	if draw(t, p.Reader(&a, thread(1))) == draw(t, p.Reader(&b, thread(2))) {
		t.Errorf("two threads draw the same numbers")
	}
	p.Seed("2")
	var q Pool
	q.Seed("1")
	if bytes.Equal(p.key, q.key) {
		t.Errorf("a second seed was ignored")
	}
}
