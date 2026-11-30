/*
 * stream-share is a project to efficiently share the use of an IPTV service.
 * Copyright (C) 2025  Lucas Duport
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU General Public License, version 3 or later.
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
	"sync/atomic"
	"testing"
	"time"
)

// A catchup read that reached the end of a stopped recording restarts the
// channel with the reader registered, and the stream resumes that recording
// over one new upstream connection; the reader's end stops it again.
func TestStartCatchupReadResumesChannel(t *testing.T) {
	var opens int64
	srv := countingUpstream(t, &opens)
	sm := catchupTestManager(t, srv, 1, 0)
	buffer, key := startLive(t, sm, srv.URL, "alice", "42")
	if !receiving(sm, "42.ts", key, 3*time.Second) {
		t.Fatal("stream should play")
	}
	disk := buffer.diskBuffer
	removeKey(sm, "42.ts", key) // no pause grace: the stream stops
	if !waitUntil(2*time.Second, func() bool { return !streamActive(sm, "42.ts") }) {
		t.Fatal("stream should stop")
	}
	<-disk.DrainDone()

	end := sm.StartCatchupRead("alice", "42.ts", "Live 42", mustURL(t, srv.URL+"/live/u/p/42.ts"))
	restarted := bufferOf(sm, "42.ts")
	if restarted == nil || !restarted.active || restarted.diskBuffer != disk || !restarted.hasReaders() {
		t.Fatal("the channel should restart on the same recording with the reader registered")
	}
	if uerr := waitReady(t, restarted); uerr != nil {
		t.Fatalf("restart failed: %v", uerr)
	}
	if !waitUntil(2*time.Second, func() bool { return disk.BytesBuffered() > 0 }) {
		t.Fatal("the resumed recording gets no data")
	}
	if n := atomic.LoadInt64(&opens); n != 2 {
		t.Fatalf("upstream opens = %d, want 2", n)
	}
	end(false)
	if !waitUntil(2*time.Second, func() bool { return !streamActive(sm, "42.ts") }) {
		t.Fatal("the reader's end should stop the restarted stream")
	}
}

// With every provider slot watched, the restart is refused: the stream
// stops without dialling the provider.
func TestStartCatchupReadRefusedWhenAllInUse(t *testing.T) {
	var opens int64
	srv := countingUpstream(t, &opens)
	sm := catchupTestManager(t, srv, 1, 0)
	_, key := startLive(t, sm, srv.URL, "bob", "43")
	if !receiving(sm, "43.ts", key, 3*time.Second) {
		t.Fatal("bob should watch 43")
	}
	stop := make(chan struct{})
	defer close(stop)
	go keepDraining(sm, "43.ts", key, stop)

	end := sm.StartCatchupRead("alice", "42.ts", "Live 42", mustURL(t, srv.URL+"/live/u/p/42.ts"))
	defer end(false)
	b := bufferOf(sm, "42.ts")
	if uerr := waitReady(t, b); uerr == nil || uerr.Key != KeyAllInUse {
		t.Fatalf("StartError = %+v, want %s", uerr, KeyAllInUse)
	}
	if !waitUntil(2*time.Second, func() bool { return !streamActive(sm, "42.ts") }) {
		t.Fatal("the refused stream should stop")
	}
	if n := atomic.LoadInt64(&opens); n != 1 {
		t.Fatalf("upstream opens = %d, want 1 (bob's)", n)
	}
}
