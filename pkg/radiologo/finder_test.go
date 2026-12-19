package radiologo

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// waitDone waits until the job for key has recorded a result.
func waitDone(t *testing.T, f *Finder, key string) {
	t.Helper()
	for i := 0; i < 200; i++ {
		f.mu.Lock()
		e, ok := f.cache[key]
		f.mu.Unlock()
		if ok && (e.Path != "" || e.MissUntil > 0) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("job did not finish")
}

func found(f *Finder, key, name, url string) chan string {
	ch := make(chan string, 1)
	f.Logo(key, name, url, func(p string) { ch <- p })
	return ch
}

func TestLogoNeverBlocks(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(5 * time.Second) }))
	defer slow.Close()
	f := New(t.TempDir(), slow.Client(), slow.URL)
	start := time.Now()
	if p := f.Logo("k", "Radio Example", slow.URL+"/x.png", func(string) {}); p != "" || time.Since(start) > 50*time.Millisecond {
		t.Fatalf("Logo = %q after %v", p, time.Since(start))
	}
}

func TestLogoProviderFirst(t *testing.T) {
	var apiHits atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { apiHits.Add(1) }))
	defer api.Close()
	prov := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(pngBytes(t, 10, 10)) }))
	defer prov.Close()
	f := New(t.TempDir(), prov.Client(), api.URL)
	ch := found(f, "k", "Radio Example", prov.URL+"/logo.png")
	select {
	case p := <-ch:
		if p == "" {
			t.Fatal("empty path")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("onFound not called")
	}
	if apiHits.Load() != 0 {
		t.Fatal("radio browser was hit")
	}
}

func TestLogoRadioBrowserFallback(t *testing.T) {
	var hits atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch {
		case strings.HasPrefix(r.URL.Path, "/json/stations/search"):
			if r.Header.Get("User-Agent") != "stream-share" || r.URL.Query().Get("name") != "Radio Example" || r.URL.Query().Get("countrycode") != "NL" {
				t.Errorf("bad request %s ua=%q", r.URL, r.Header.Get("User-Agent"))
			}
			fmt.Fprintf(w, `[{"name":"Other","favicon":"%s/o.png","votes":99},{"name":"Radio Example","favicon":"%s/fav.png","votes":10}]`, srv.URL, srv.URL)
		case r.URL.Path == "/fav.png":
			w.Write(pngBytes(t, 10, 10))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	f := New(t.TempDir(), srv.Client(), srv.URL)
	p := <-found(f, "k", "NL| Radio Example", srv.URL+"/missing.png")
	if p == "" {
		t.Fatal("no path")
	}
	n := hits.Load()
	if got := f.Logo("k", "NL| Radio Example", "", nil); got != p {
		t.Fatalf("second call = %q, want %q", got, p)
	}
	if hits.Load() != n {
		t.Fatal("second call made requests")
	}
	// survives a restart
	if got := New(f.dir, srv.Client(), srv.URL).Logo("k", "x", "", nil); got != p {
		t.Fatalf("after reload = %q, want %q", got, p)
	}
}

func TestLogoMissCached(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); w.Write([]byte("[]")) }))
	defer srv.Close()
	f := New(t.TempDir(), srv.Client(), srv.URL)
	f.Logo("k", "Radio Example", "", func(string) { t.Error("unexpected hit") })
	waitDone(t, f, "k")
	n := hits.Load()
	if p := f.Logo("k", "Radio Example", "", nil); p != "" || hits.Load() != n {
		t.Fatal("miss not cached")
	}
}

func TestLogoRejectsBadImages(t *testing.T) {
	for name, body := range map[string][]byte{
		"html": []byte("<html>nope</html>"),
		"big":  append(pngBytes(t, 10, 10), make([]byte, 2<<20)...),
		"huge": pngBytes(t, 5000, 5000),
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(body) }))
			defer srv.Close()
			f := New(t.TempDir(), srv.Client(), srv.URL+"/none") // API path 404s
			f.Logo("k", "Radio Example", srv.URL+"/l.png", func(string) { t.Error("unexpected hit") })
			waitDone(t, f, "k")
		})
	}
}
