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

package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lucasduport/stream-share/pkg/catchup"
	"github.com/lucasduport/stream-share/pkg/provider"
	"github.com/lucasduport/stream-share/pkg/session"
)

// writeBuffered writes n bytes of b to buf and waits until they are on disk.
func writeBuffered(t *testing.T, buf *catchup.DiskBuffer, b byte, n int) {
	t.Helper()
	want := buf.BytesBuffered() + int64(n)
	buf.Write(bytes.Repeat([]byte{b}, n))
	for deadline := time.Now().Add(3 * time.Second); buf.BytesBuffered() < want; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("buffer stuck at %d bytes, want %d", buf.BytesBuffered(), want)
		}
	}
}

// openWriter is a blockingWriter that does not block.
func openWriter() *blockingWriter {
	w := &blockingWriter{ResponseRecorder: httptest.NewRecorder(), writing: make(chan struct{}), release: make(chan struct{})}
	close(w.release)
	return w
}

func waitSent(t *testing.T, w *blockingWriter, n int64) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); w.written.Load() < n; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("reader sent %d bytes, want %d", w.written.Load(), n)
		}
	}
}

// A rewind that reaches the end of a stopped recording restarts the channel
// and keeps reading the recording, which the restarted stream continues: no
// hand-off to live, so a player that reads ahead and then idles longer than
// the live stall limit is not cut, and only one provider connection opens.
func TestRewindPastStoppedRecordingRestartsChannel(t *testing.T) {
	var opens atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/live/user/prov/42.ts" {
			_, _ = w.Write([]byte("x"))
			return
		}
		opens.Add(1)
		chunk := bytes.Repeat([]byte{'L'}, 32<<10)
		for r.Context().Err() == nil {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(time.Millisecond)
		}
	}))
	t.Cleanup(up.Close)
	var sm *session.SessionManager
	front, _ := viewerRouteFixtureWith(t, "", func(c *Config) {
		sm = c.sessionManager
		c.XtreamBaseURL = up.URL
		cm := catchup.New(true, t.TempDir(), 3)
		c.catchupManager = cm
		c.sessionManager.SetCatchupManager(cm)
		c.sessionManager.SetProviderSlots(provider.New(func() int { return 1 }))
		c.sessionManager.SetClientStallTimeout(100 * time.Millisecond)
		c.sessionManager.SetPauseStallTimeout(100 * time.Millisecond)
		c.sessionManager.SetPauseGrace(time.Minute) // live delivery cuts a stalled sole viewer
		buf := cm.StartBuffer("42")
		writeBuffered(t, buf, 'a', 4096)
		stopBuffer(t, buf)
	})

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(front + "/timeshift/me/pw/60/" + time.Now().UTC().Truncate(time.Minute).Format(timeshiftLayout) + "/42.ts")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = resp.Body.Close()
		// The read's end leaves the stream in its pause grace: stop it.
		for deadline := time.Now().Add(3 * time.Second); !sm.ReleasePausedStream("42") && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
		}
	}()
	recorded := make([]byte, 4096)
	if _, err := io.ReadFull(resp.Body, recorded); err != nil || strings.Trim(string(recorded), "a") != "" {
		t.Fatalf("recorded part: %v", err)
	}
	time.Sleep(time.Second) // read ahead, then idle past the stall limit
	more := make([]byte, 64<<10)
	sawLive := false
	for until := time.Now().Add(time.Second); time.Now().Before(until); { // past what socket buffers held
		n, err := resp.Body.Read(more)
		if err != nil {
			t.Fatalf("the read ended instead of following the restarted recording: %v", err)
		}
		sawLive = sawLive || bytes.Contains(more[:n], []byte{'L'})
	}
	if !sawLive {
		t.Fatal("no data from the restarted stream")
	}
	if n := opens.Load(); n != 1 {
		t.Fatalf("provider connections = %d, want 1", n)
	}
}

// A reader idle at the end of the recording when the stream stops restarts
// it once and keeps tailing; a second stop ends the read.
func TestReaderIdleAtStopRestartsRecording(t *testing.T) {
	cm := catchup.New(true, t.TempDir(), 1)
	t.Cleanup(cm.Cleanup)
	start := time.Now()
	buf := cm.StartBuffer("5")
	writeBuffered(t, buf, 'a', 4096)

	w := openWriter()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	var restarts atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&Config{}).serveFromCatchupBuffer(ctx, buf, start, func() {
			restarts.Add(1)
			cm.StartBuffer("5")
		})
	}()
	waitSent(t, w, 4096) // idle at the end while recording
	cm.StopBuffer("5")
	for deadline := time.Now().Add(3 * time.Second); buf.Stopped(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the idle reader did not restart the recording")
		}
	}
	writeBuffered(t, buf, 'b', 4096)
	waitSent(t, w, 8192)
	cm.StopBuffer("5")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a second stop should end the read")
	}
	if restarts.Load() != 1 {
		t.Fatalf("restarts = %d, want 1", restarts.Load())
	}
}

// A reader in the previous file continues with the file that follows it,
// not the current one: two restarts while it reads skip no recording.
func TestReaderInPrevSkipsNoFile(t *testing.T) {
	cm := catchup.New(true, t.TempDir(), 1)
	t.Cleanup(cm.Cleanup)
	start := time.Now()
	buf := cm.StartBuffer("5")
	writeBuffered(t, buf, 'a', 4096)
	restart := func() {
		cm.StopBuffer("5")
		<-buf.DrainDone()
		time.Sleep(time.Millisecond) // distinct file names
		cm.StartBuffer("5")
	}
	restart()
	writeBuffered(t, buf, 'b', 4096)

	w := &blockingWriter{ResponseRecorder: httptest.NewRecorder(), writing: make(chan struct{}), release: make(chan struct{})}
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&Config{}).serveFromCatchupBuffer(ctx, buf, start, nil)
	}()
	<-w.writing // inside the first file, now prev
	restart()
	writeBuffered(t, buf, 'c', 4096)
	close(w.release)
	waitSent(t, w, 3*4096)
	cm.StopBuffer("5")
	<-done
	if got, want := w.Body.String(), strings.Repeat("a", 4096)+strings.Repeat("b", 4096)+strings.Repeat("c", 4096); got != want {
		t.Fatalf("reader got %d bytes, want %d in recording order", len(got), len(want))
	}
}
