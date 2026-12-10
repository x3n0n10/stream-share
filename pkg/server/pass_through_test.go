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
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lucasduport/stream-share/pkg/config"
	"github.com/lucasduport/stream-share/pkg/session"
)

// passThroughFront mounts the live route of a pass-through Config pointed at
// provider and returns the front server players talk to.
func passThroughFront(t *testing.T, provider string, withSessions bool) *httptest.Server {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c := &Config{ProxyConfig: &config.ProxyConfig{PassThrough: true, XtreamBaseURL: provider, XtreamUser: "provuser", XtreamPassword: "provsecret"}, imageSeal: testImageKey}
	if withSessions {
		c.sessionManager = session.NewSessionManager(nil)
		t.Cleanup(c.sessionManager.Stop)
	}
	r := gin.New()
	r.GET("/live/:username/:password/:id", c.xtreamStreamLive)
	r.GET("/img", c.assetProxy)
	front := httptest.NewServer(r)
	t.Cleanup(front.Close)
	return front
}

func TestPassThroughEachRequestOwnUpstream(t *testing.T) {
	for _, tc := range []struct{ name, first, second string }{
		{"different channels", "1.ts", "2.ts"},
		{"same channel", "1.ts", "1.ts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var nexts []chan struct{} // one per upstream request, in arrival order
			done := make(chan struct{})
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next := make(chan struct{})
				mu.Lock()
				nexts = append(nexts, next)
				mu.Unlock()
				w.Header().Set("Content-Type", "video/mp2t")
				for {
					_, _ = w.Write([]byte("CHUNK"))
					w.(http.Flusher).Flush()
					select {
					case <-next:
					case <-done:
						return
					case <-r.Context().Done():
						return
					}
				}
			}))
			defer up.Close()
			defer close(done)
			front := passThroughFront(t, up.URL, true)

			open := func(id string) (net.Conn, []byte) {
				conn, err := net.Dial("tcp", strings.TrimPrefix(front.URL, "http://"))
				if err != nil {
					t.Fatal(err)
				}
				_, _ = conn.Write([]byte("GET /live/u/p/" + id + " HTTP/1.1\r\nHost: x\r\n\r\n"))
				return conn, readUntil(t, conn, "CHUNK")
			}
			c1, head := open(tc.first)
			defer func() { _ = c1.Close() }()
			if !strings.HasPrefix(string(head), "HTTP/1.1 200") {
				t.Fatalf("first stream: %q", head)
			}
			c2, _ := open(tc.second)
			defer func() { _ = c2.Close() }()

			mu.Lock()
			got := append([]chan struct{}(nil), nexts...)
			mu.Unlock()
			if len(got) != 2 {
				t.Fatalf("provider requests = %d, want 2", len(got))
			}
			// Stream 1 was fully open before stream 2, so it is nexts[0]; it must still flow.
			got[0] <- struct{}{}
			readUntil(t, c1, "CHUNK")
		})
	}
}

// readUntil reads conn until it has seen want, with a short deadline.
func readUntil(t *testing.T, conn net.Conn, want string) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var got []byte
	buf := make([]byte, 4096)
	for !strings.Contains(string(got), want) {
		n, err := conn.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			t.Fatalf("read %q: %v (got %q)", want, err, got)
		}
	}
	return got
}

func TestPassThroughFollowsRedirect(t *testing.T) {
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write([]byte("TS-BYTES"))
	}))
	defer second.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.URL+"/x.ts?username=secretuser", http.StatusFound)
	}))
	defer up.Close()
	front := passThroughFront(t, up.URL, true)

	resp, err := http.Get(front.URL + "/live/u/p/1.ts")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "TS-BYTES" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	if resp.Header.Get("Location") != "" {
		t.Fatalf("Location leaked: %q", resp.Header.Get("Location"))
	}
	for _, secret := range []string{strings.TrimPrefix(up.URL, "http://"), strings.TrimPrefix(second.URL, "http://"), "secretuser"} {
		if strings.Contains(string(body), secret) {
			t.Fatalf("body contains %q", secret)
		}
		for k, v := range resp.Header {
			if strings.Contains(strings.Join(v, " "), secret) {
				t.Fatalf("header %s contains %q", k, secret)
			}
		}
	}
}

func TestPassThroughRewritesManifest(t *testing.T) {
	var host string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".ts") {
			_, _ = w.Write([]byte("SEG:" + r.URL.Path))
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:4,\n1_0001.ts\n#EXTINF:4,\n/hls/abc/seg1.ts\n"))
	}))
	defer up.Close()
	u, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	host = u.Host
	front := passThroughFront(t, up.URL, true)

	resp, err := http.Get(front.URL + "/live/u/p/1.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	for _, secret := range []string{host, url.QueryEscape(host), "provuser", "provsecret"} {
		if strings.Contains(string(body), secret) {
			t.Fatalf("manifest leaks %q: %q", secret, body)
		}
	}
	var segs []string
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		if !strings.HasPrefix(line, "#") {
			segs = append(segs, line)
		}
	}
	if len(segs) != 2 {
		t.Fatalf("segment lines = %q", segs)
	}
	for _, seg := range segs {
		if !strings.HasPrefix(seg, front.URL+"/") {
			t.Fatalf("segment line %q not on %s", seg, front.URL)
		}
	}
	// round trip: the relative segment resolves against the credentialed stream URL
	sr, err := http.Get(segs[0])
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sr.Body.Close() }()
	got, _ := io.ReadAll(sr.Body)
	if sr.StatusCode != http.StatusOK || string(got) != "SEG:/live/provuser/provsecret/1_0001.ts" {
		t.Fatalf("segment fetch: %d %q", sr.StatusCode, got)
	}
}

// Provider headers that name the provider or set state never reach the player.
func TestPassThroughDropsProviderHeaders(t *testing.T) {
	drop := []string{"Set-Cookie", "Content-Location", "Location", "Link", "Server"}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range drop {
			w.Header().Set(h, "http://provider.example/x")
		}
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write([]byte("TS"))
	}))
	defer up.Close()
	front := passThroughFront(t, up.URL, true)

	resp, err := http.Get(front.URL + "/live/u/p/1.ts")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.Header.Get("Content-Type") != "video/mp2t" {
		t.Fatalf("Content-Type = %q", resp.Header.Get("Content-Type"))
	}
	for _, h := range drop {
		if v := resp.Header.Get(h); v != "" {
			t.Errorf("%s reached the player: %q", h, v)
		}
	}
}

func TestPassThroughWithoutSessionManager(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("LIVE"))
	}))
	defer up.Close()
	front := passThroughFront(t, up.URL, false)

	resp, err := http.Get(front.URL + "/live/u/p/1.ts")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "LIVE" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
}
