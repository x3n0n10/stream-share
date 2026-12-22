/*
 * stream-share is a project to efficiently share the use of an IPTV service.
 * Copyright (C) 2025  Lucas Duport
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 */

package session

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucasduport/stream-share/pkg/tsutil"
)

// fakeTransform emits "X"+chunk from its own goroutine (as an ffmpeg reader
// would), and gives up from write number giveUpAt on (0 = never).
type fakeTransform struct {
	giveUpAt int64
	writes   atomic.Int64
	closed   atomic.Int64
	out      chan []byte
	quiet    bool         // emit nothing
	tag      func([]byte) // if set, Write emits "X" itself before giving up
	wg       sync.WaitGroup
}

func newFakeTransform(emit func([]byte), giveUpAt int64, quiet bool) *fakeTransform {
	f := &fakeTransform{giveUpAt: giveUpAt, quiet: quiet, out: make(chan []byte, 4096)}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for c := range f.out {
			emit(append([]byte("X"), c...))
		}
	}()
	return f
}

func (f *fakeTransform) Write(chunk []byte) bool {
	if n := f.writes.Add(1); f.giveUpAt > 0 && n >= f.giveUpAt {
		return false
	}
	if f.tag != nil {
		f.tag([]byte("X"))
		return true
	}
	if !f.quiet {
		select {
		case f.out <- chunk:
		default:
		}
	}
	return true
}

func (f *fakeTransform) Close() {
	if f.closed.Add(1) == 1 {
		close(f.out)
		f.wg.Wait()
	}
}

// fakeFactory records every call and the transforms it made.
type fakeFactory struct {
	mu       sync.Mutex
	made     []*fakeTransform
	giveUpAt int64
	quiet    bool
	tag      bool
}

func (ff *fakeFactory) factory(streamID, streamType string, emit func([]byte)) Transform {
	ff.mu.Lock()
	defer ff.mu.Unlock()
	f := newFakeTransform(emit, ff.giveUpAt, ff.quiet)
	if ff.tag {
		f.tag = emit
	}
	ff.made = append(ff.made, f)
	return f
}

func (ff *fakeFactory) list() []*fakeTransform {
	ff.mu.Lock()
	defer ff.mu.Unlock()
	return append([]*fakeTransform(nil), ff.made...)
}

// collect reads client key's data for d.
func collect(t *testing.T, sm *SessionManager, streamID, key string, d time.Duration) []byte {
	t.Helper()
	ch, ok := sm.GetClientChannel(streamID, key)
	if !ok {
		t.Fatalf("client %s not attached", key)
	}
	var got []byte
	deadline := time.After(d)
	for {
		select {
		case c, ok := <-ch:
			if !ok {
				return got
			}
			got = append(got, c...)
		case <-deadline:
			return got
		}
	}
}

func TestTransformOutputReplacesRaw(t *testing.T) {
	var opens int64
	srv := countingUpstream(t, &opens) // payload: zero bytes
	defer srv.Close()
	sm := newTestManager()
	defer sm.Stop()
	ff := &fakeFactory{}
	sm.SetTransformFactory(ff.factory)

	_, key := startLive(t, sm, srv.URL, "alice", "42")
	got := collect(t, sm, "42.ts", key, 300*time.Millisecond)
	removeKey(sm, "42.ts", key)
	if len(got) == 0 {
		t.Fatal("client got nothing")
	}
	if n := bytes.Count(got, []byte("X")); n == 0 || bytes.Count(got, []byte{0})+n != len(got) {
		t.Fatalf("client got bytes other than transformed output")
	}
	if got[0] != 'X' {
		t.Fatalf("first byte %q, want transformed output", got[0])
	}
}

// tsUpstream serves MPEG-TS packets of one PID, each with an empty-flag
// adaptation field and 0xFF payload (never a false sync byte).
func tsUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	pkt := bytes.Repeat([]byte{0xFF}, tsutil.PacketSize)
	copy(pkt, []byte{tsutil.SyncByte, 0x01, 0x00, 0x30, 1, 0x00})
	payload := bytes.Repeat(pkt, 20)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		for {
			if _, err := w.Write(payload); err != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}))
}

// A transform that gave up after its own output: the raw stream's clock
// jumps, so its first packet is flagged.
func TestTransformGiveUpEmitsRawWithDiscontinuity(t *testing.T) {
	if n := giveUpFlags(t, &fakeFactory{giveUpAt: 3, tag: true}); n != 1 {
		t.Fatalf("discontinuity flags = %d, want 1", n)
	}
}

// A transform that gave up before emitting anything of its own: clients
// only ever see the raw stream, so there is no clock jump to flag.
func TestTransformGiveUpBeforeOutputNoDiscontinuity(t *testing.T) {
	if n := giveUpFlags(t, &fakeFactory{giveUpAt: 3, quiet: true}); n != 0 {
		t.Fatalf("discontinuity flags = %d, want 0", n)
	}
}

// giveUpFlags runs a stream through ff and counts the discontinuity flags in
// the raw TS the client gets after the transform's "X" output.
func giveUpFlags(t *testing.T, ff *fakeFactory) int {
	t.Helper()
	srv := tsUpstream(t)
	defer srv.Close()
	sm := newTestManager()
	defer sm.Stop()
	sm.SetTransformFactory(ff.factory)

	_, key := startLive(t, sm, srv.URL, "alice", "42")
	got := collect(t, sm, "42.ts", key, 300*time.Millisecond)
	removeKey(sm, "42.ts", key)
	start := len(got) - len(bytes.TrimLeft(got, "X"))
	if ff.tag && start == 0 {
		t.Fatal("no transform output before the give-up")
	}
	if start >= len(got) || got[start] != tsutil.SyncByte || len(got)-start < 10*tsutil.PacketSize {
		t.Fatalf("client got %d bytes, want raw TS after the give-up", len(got))
	}
	flagged := 0
	for i := start; i+tsutil.PacketSize <= len(got); i += tsutil.PacketSize {
		if got[i] != tsutil.SyncByte {
			t.Fatalf("lost sync at %d", i)
		}
		if got[i+5]&0x80 != 0 {
			if i != start {
				t.Fatalf("discontinuity at packet %d, want the first", (i-start)/tsutil.PacketSize)
			}
			flagged++
		}
	}
	return flagged
}

func TestTransformNotForReaderOnly(t *testing.T) {
	var opens int64
	srv := countingUpstream(t, &opens)
	sm := catchupTestManager(t, srv, 1, time.Minute)
	ff := &fakeFactory{}
	sm.SetTransformFactory(ff.factory)

	end := sm.StartCatchupRead("alice", "42.ts", "Live 42", mustURL(t, srv.URL+"/live/u/p/42.ts"))
	defer end(false)
	if !waitUntil(3*time.Second, func() bool { return atomic.LoadInt64(&opens) >= 1 }) {
		t.Fatal("reader-only stream should start")
	}
	if n := len(ff.list()); n != 0 {
		t.Fatalf("factory calls = %d, want 0 for a reader-only start", n)
	}
}

func TestTransformSurvivesReconnect(t *testing.T) {
	var opens int64
	drop := make(chan struct{})
	sm, base := reconnectManager(t, &opens, drop, false)
	ff := &fakeFactory{}
	sm.SetTransformFactory(ff.factory)
	_, key := startLive(t, sm, base, "alice", "42")
	stallOut(t, sm, "42.ts", key)

	close(drop)
	if !waitUntil(3*time.Second, func() bool { return atomic.LoadInt64(&opens) >= 2 }) {
		t.Fatalf("upstream opens = %d, want a reconnect", atomic.LoadInt64(&opens))
	}
	made := ff.list()
	if len(made) != 1 {
		t.Fatalf("factory calls = %d, want 1", len(made))
	}
	before := made[0].writes.Load()
	if !waitUntil(3*time.Second, func() bool { return made[0].writes.Load() > before }) {
		t.Fatal("the same transform should keep receiving after the reconnect")
	}
	if made[0].closed.Load() != 0 {
		t.Fatal("transform closed across a reconnect")
	}
}

func TestTransformClosedWhenStreamStops(t *testing.T) {
	var opens int64
	srv := countingUpstream(t, &opens)
	defer srv.Close()
	sm := newTestManager()
	defer sm.Stop()
	ff := &fakeFactory{}
	sm.SetTransformFactory(ff.factory)

	_, key := startLive(t, sm, srv.URL, "alice", "42")
	if !receiving(sm, "42.ts", key, 3*time.Second) {
		t.Fatal("stream should play")
	}
	removeKey(sm, "42.ts", key)
	made := ff.list()
	if len(made) != 1 {
		t.Fatalf("factory calls = %d, want 1", len(made))
	}
	if !waitUntil(3*time.Second, func() bool { return made[0].closed.Load() >= 1 }) {
		t.Fatal("transform not closed when the stream stopped")
	}
	// Close is the pump's last deferred call, so the pump has exited: no later Close can come.
	if n := made[0].closed.Load(); n != 1 {
		t.Fatalf("Close calls = %d, want 1", n)
	}
}
