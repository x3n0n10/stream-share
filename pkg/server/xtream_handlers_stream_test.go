/*
 * stream-share is a project to efficiently share the use of an IPTV service.
 * Copyright (C) 2026  x3n0n10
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

package server

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lucasduport/stream-share/pkg/catchup"
	"github.com/lucasduport/stream-share/pkg/config"
	"github.com/lucasduport/stream-share/pkg/session"
)

func resetHlsRedirectCache() {
	hlsChannelsRedirectURLLock.Lock()
	hlsChannelsRedirectURL = map[string]url.URL{}
	hlsChannelsRedirectURLLock.Unlock()
}

// TestXtreamApiGetRewritesHostPerRequest mirrors
// TestXtreamGetRewritesHostPerRequest in xtream_handlers_api_test.go: the
// same cached file (populated via cacheXtreamM3u/marshallInto, containing
// relative track URIs and tvg-logo values) is served through xtreamApiGet
// to two different requesting hosts, and each response must carry its own
// host prefix with no leakage from the other.
func TestXtreamApiGetRewritesHostPerRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)

	dir := t.TempDir()
	cachedPath := filepath.Join(dir, "cached.m3u")
	cachedBody := "#EXTM3U\n" +
		`#EXTINF:-1 tvg-logo="/img?url=http%3A%2F%2Fupstream.example.com%2Flogo.png", Channel One` + "\n" +
		"/anti/user/pass/0/stream1\n"
	if err := os.WriteFile(cachedPath, []byte(cachedBody), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	c := &Config{ProxyConfig: &config.ProxyConfig{
		M3UFileName:        "playlist.m3u",
		M3UCacheExpiration: 24,
	}}

	xtreamM3uCacheLock.Lock()
	xtreamM3uCache["apiget"] = cacheMeta{cachedPath, time.Now()}
	xtreamM3uCacheLock.Unlock()
	defer func() {
		xtreamM3uCacheLock.Lock()
		delete(xtreamM3uCache, "apiget")
		xtreamM3uCacheLock.Unlock()
	}()

	call := func(host string) string {
		w := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(w)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/xtream/apiget", nil)
		ctx.Request.Host = host
		c.xtreamApiGet(ctx)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}

	bodyA := call("host-a.example.com")
	bodyB := call("host-b.example.com:9090")

	if !strings.Contains(bodyA, "http://host-a.example.com/anti/user/pass/0/stream1") {
		t.Errorf("bodyA %q does not use host-a", bodyA)
	}
	if !strings.Contains(bodyB, "http://host-b.example.com:9090/anti/user/pass/0/stream1") {
		t.Errorf("bodyB %q does not use host-b", bodyB)
	}
	if strings.Contains(bodyA, "host-b") || strings.Contains(bodyB, "host-a") {
		t.Errorf("the same cached file leaked the other request's host: bodyA=%q bodyB=%q", bodyA, bodyB)
	}
}

func TestXtreamHlsStreamRewritesManifestHost(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resetHlsRedirectCache()
	defer resetHlsRedirectCache()

	segmentServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("/hlsr/tok1/upstreamuser/upstreampass/chan1/hash1/seg1.ts\n"))
	}))
	defer segmentServer.Close()
	segURL, err := url.Parse(segmentServer.URL)
	if err != nil {
		t.Fatalf("url.Parse segmentServer: %v", err)
	}

	firstHop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, segmentServer.URL+"/hls/tok1/chan1_1", http.StatusFound)
	}))
	defer firstHop.Close()
	firstHopURL, err := url.Parse(firstHop.URL)
	if err != nil {
		t.Fatalf("url.Parse firstHop: %v", err)
	}

	hlsChannelsRedirectURLLock.Lock()
	hlsChannelsRedirectURL["chan1.m3u8"] = *firstHopURL
	hlsChannelsRedirectURLLock.Unlock()

	c := &Config{ProxyConfig: &config.ProxyConfig{
		HostConfig:     &config.HostConfiguration{Hostname: "proxy.example.com"},
		AdvertisedPort: 8080,
		XtreamUser:     "upstreamuser",
		XtreamPassword: "upstreampass",
		User:           "localuser",
		Password:       "localpass",
	}, imageSeal: testImageKey}

	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/hls/tok1/chan1_1", nil)
	ctx.Request.Host = "proxy.example.com:8080"
	ctx.Params = gin.Params{{Key: "token", Value: "tok1"}, {Key: "chunk", Value: "chan1_1"}, {Key: "id", Value: "chan1"}}

	c.xtreamHlsStream(ctx)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	wantSegment := "http://proxy.example.com:8080" + c.proxyImagePath(segURL.Scheme+"://"+segURL.Host+"/hlsr/tok1/upstreamuser/upstreampass/chan1/hash1/seg1.ts")
	if !strings.Contains(w.Body.String(), wantSegment) {
		t.Errorf("body %q does not contain rewritten segment URI %q", w.Body.String(), wantSegment)
	}
	if strings.Contains(w.Body.String(), "/localuser/localpass/") {
		t.Errorf("body %q still contains a credential-swapped path instead of a proxied URL", w.Body.String())
	}
}

func TestHlsXtreamStreamRewritesManifestHost(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resetHlsRedirectCache()
	defer resetHlsRedirectCache()

	segmentServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("segment1.ts\n"))
	}))
	defer segmentServer.Close()
	segURL, err := url.Parse(segmentServer.URL)
	if err != nil {
		t.Fatalf("url.Parse segmentServer: %v", err)
	}

	firstHop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, segmentServer.URL+"/media.m3u8", http.StatusFound)
	}))
	defer firstHop.Close()
	firstHopURL, err := url.Parse(firstHop.URL)
	if err != nil {
		t.Fatalf("url.Parse firstHop: %v", err)
	}

	c := &Config{ProxyConfig: &config.ProxyConfig{
		HostConfig:     &config.HostConfiguration{Hostname: "proxy.example.com"},
		AdvertisedPort: 8080,
	}, imageSeal: testImageKey}

	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/hlsr/tok1/u/p/chan1/hash1/seg1.ts", nil)
	ctx.Request.Host = "proxy.example.com:8080"
	ctx.Params = gin.Params{{Key: "id", Value: ""}}

	c.hlsXtreamStream(ctx, firstHopURL)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	wantSegment := "http://proxy.example.com:8080" + c.proxyImagePath(segURL.Scheme+"://"+segURL.Host+"/segment1.ts")
	if !strings.Contains(w.Body.String(), wantSegment) {
		t.Errorf("body %q does not contain rewritten segment URI %q", w.Body.String(), wantSegment)
	}
}

// Viewer-credential routes must behave like the provider-credential ones:
// filtered live ids are refused and permitted ids reach the provider with the
// provider's credentials.
func TestViewerCredentialRoutesUseStreamHandlers(t *testing.T) {
	var mu sync.Mutex
	var seen string
	catalog := filterProvider(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("action") != "" {
			catalog.Config.Handler.ServeHTTP(w, r)
			return
		}
		mu.Lock()
		seen = r.URL.EscapedPath()
		mu.Unlock()
		_, _ = w.Write([]byte("x"))
	}))
	t.Cleanup(up.Close)

	c := filteredTestConfig(t, up.URL, aOnlyNoAdult)
	c.User, c.Password = "me", "pw"
	c.sessionManager = session.NewSessionManager(nil)
	t.Cleanup(c.sessionManager.Stop)
	if _, err := c.getCachedLiveStreamsCatalog(); err != nil {
		t.Fatal(err)
	}

	viewer := gin.New()
	c.addProxyCredentialRoutes(viewer)
	provider := gin.New()
	c.xtreamRoutes(&provider.RouterGroup)
	get := func(r *gin.Engine, path string) int {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Code
	}

	if v, p := get(viewer, "/live/me/pw/2.ts"), get(provider, "/live/prov/secret/2.ts"); v != http.StatusNotFound || v != p {
		t.Fatalf("filtered id: viewer route %d, provider route %d, want both 404", v, p)
	}

	front := httptest.NewServer(viewer)
	t.Cleanup(front.Close)
	resp, err := http.Get(front.URL + "/live/me/pw/42.ts")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	mu.Lock()
	defer mu.Unlock()
	if want := "/live/prov/secret/42.ts"; seen != want {
		t.Fatalf("provider saw %q (status %d), want %q", seen, resp.StatusCode, want)
	}
}

func TestParseTimeshiftStartIsUTC(t *testing.T) {
	ams, err := time.LoadLocation("Europe/Amsterdam")
	if err != nil {
		t.Skip("Europe/Amsterdam zone data unavailable")
	}
	orig := time.Local
	time.Local = ams
	t.Cleanup(func() { time.Local = orig })

	got, err := parseTimeshiftStart("2026-11-10:19-00")
	if err != nil || !got.Equal(time.Date(2026, 11, 10, 19, 0, 0, 0, time.UTC)) {
		t.Fatalf("got %v, %v; want 2026-11-10T19:00:00Z", got, err)
	}
	got, err = parseTimeshiftStart("1762801200")
	if err != nil || !got.Equal(time.Unix(1762801200, 0)) {
		t.Fatalf("unix: got %v, %v", got, err)
	}
	if _, err := parseTimeshiftStart("bad"); err == nil {
		t.Fatal("expected error for bad input")
	}
}

// A catchup viewer tailing the buffer's current file follows it when the
// buffer rotates to a new file, instead of waiting on the old one.
func TestCatchupReaderFollowsRotation(t *testing.T) {
	const limit = 1 << 20 // rotation happens once a file holds this much
	start := time.Now()
	buf, err := catchup.NewDiskBuffer(t.TempDir(), "5", start, limit)
	if err != nil {
		t.Fatal(err)
	}
	waitBuffered := func(n int64) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); buf.BytesBuffered() < n; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("buffer stuck at %d bytes, want %d", buf.BytesBuffered(), n)
			}
		}
	}
	buf.Write(bytes.Repeat([]byte{'a'}, limit/2))
	waitBuffered(limit / 2)

	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&Config{}).serveFromCatchupBuffer(ctx, buf, start, nil)
	}()
	time.Sleep(500 * time.Millisecond) // the reader is now tailing the first file

	buf.Write(bytes.Repeat([]byte{'b'}, limit/2)) // fills the first file: rotation
	buf.Write(bytes.Repeat([]byte{'c'}, limit/4)) // lands in the new file
	time.Sleep(300 * time.Millisecond)
	buf.Stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reader did not finish after the buffer stopped")
	}
	if got, want := w.Body.Len(), limit+limit/4; got != want {
		t.Fatalf("reader got %d bytes, want %d (data after the rotation lost)", got, want)
	}
}

// blockingWriter holds every write until release closes, like a player
// taking data slowly.
type blockingWriter struct {
	*httptest.ResponseRecorder
	writing chan struct{}
	release chan struct{}
	once    sync.Once
	written atomic.Int64
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.writing) })
	<-w.release
	n, err := w.ResponseRecorder.Write(p)
	w.written.Add(int64(n))
	return n, err
}

// A live stream stops with nobody reading its catchup buffer; a timeshift
// read that starts within the grace keeps the files past the grace while it
// runs (the player's next request must still find them).
func TestTimeshiftReadDuringGraceKeepsBuffer(t *testing.T) {
	cm := catchup.New(true, t.TempDir(), 1)
	cm.SetGracePeriod(50 * time.Millisecond)
	start := time.Now()
	buf := cm.StartBuffer("5")
	buf.Write(bytes.Repeat([]byte{'a'}, 4096))
	for deadline := time.Now().Add(3 * time.Second); buf.BytesBuffered() < 4096; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("buffer never got the data")
		}
	}
	file := buf.FilePath()
	cm.StopBuffer("5") // the stream stopped, no reader

	w := &blockingWriter{ResponseRecorder: httptest.NewRecorder(), writing: make(chan struct{}), release: make(chan struct{})}
	ctx, _ := gin.CreateTestContext(w)
	reqCtx, cancel := context.WithCancel(context.Background())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/", nil).WithContext(reqCtx)
	ctx.Params = gin.Params{{Key: "duration", Value: "60"}, {Key: "start", Value: strconv.FormatInt(start.Unix(), 10)}, {Key: "id", Value: "5.ts"}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&Config{catchupManager: cm}).xtreamStreamTimeshift(ctx)
	}()
	select {
	case <-w.writing:
	case <-time.After(3 * time.Second):
		t.Fatal("the read never started")
	}
	time.Sleep(150 * time.Millisecond) // 3x the grace, the read still running
	_, statErr := os.Stat(file)
	cancel()
	close(w.release)
	<-done
	if statErr != nil {
		t.Fatalf("catchup file deleted under a running read: %v", statErr)
	}
}

// A reader tailing a stopped buffer keeps receiving once StartBuffer resumes
// that buffer, instead of ending at the old file's end.
func TestCatchupReaderFollowsResume(t *testing.T) {
	cm := catchup.New(true, t.TempDir(), 1)
	t.Cleanup(cm.Cleanup)
	start := time.Now()
	buf := cm.StartBuffer("5")
	waitBuffered := func(b *catchup.DiskBuffer, n int64) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); b.BytesBuffered() < n; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("buffer stuck at %d bytes, want %d", b.BytesBuffered(), n)
			}
		}
	}
	buf.Write(bytes.Repeat([]byte{'a'}, 4096))
	waitBuffered(buf, 4096)
	cm.StopBuffer("5")
	<-buf.DrainDone()

	w := &blockingWriter{ResponseRecorder: httptest.NewRecorder(), writing: make(chan struct{}), release: make(chan struct{})}
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&Config{}).serveFromCatchupBuffer(ctx, buf, start, nil)
	}()
	<-w.writing // the reader is inside the stopped buffer's file

	resumed := cm.StartBuffer("5")
	resumed.Write(bytes.Repeat([]byte{'b'}, 4096))
	waitBuffered(resumed, 4096)
	close(w.release)
	waitSent := func(n int64) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); w.written.Load() < n; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("reader sent %d bytes, want %d (did not follow the resume)", w.written.Load(), n)
			}
		}
	}
	waitSent(8192) // the reader caught up and tails the resumed file
	resumed.Write(bytes.Repeat([]byte{'c'}, 4096))
	waitSent(12288)
	cm.StopBuffer("5")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reader did not finish after the buffer stopped")
	}
	if got, want := w.Body.String(), strings.Repeat("a", 4096)+strings.Repeat("b", 4096)+strings.Repeat("c", 4096); got != want {
		t.Fatalf("reader got %d bytes, want %d (did not follow the resume)", len(got), len(want))
	}
}
