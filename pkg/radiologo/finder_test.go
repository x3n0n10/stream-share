package radiologo

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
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
			f.writeMu.Lock() // record holds writeMu until the cache file is written
			defer f.writeMu.Unlock()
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
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
	}))
	defer slow.Close()
	f := New(t.TempDir(), slow.Client(), slow.URL)
	start := time.Now()
	if p := f.Logo("k", "Radio Example", slow.URL+"/x.png", func(string) {}); p != "" || time.Since(start) > 50*time.Millisecond {
		t.Fatalf("Logo = %q after %v", p, time.Since(start))
	}
	close(release)
	waitDone(t, f, "k") // let the background job end before the test does
}

func TestLogoProviderFirst(t *testing.T) {
	var apiHits atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { apiHits.Add(1) }))
	defer api.Close()
	prov := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(pngBytes(t, 10, 10)) }))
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
			if r.Header.Get("User-Agent") != "stream-share" || r.URL.Query().Has("name") || r.URL.Query().Get("countrycode") != "NL" {
				t.Errorf("bad request %s ua=%q", r.URL, r.Header.Get("User-Agent"))
			}
			_, _ = fmt.Fprintf(w, `[{"name":"Other","favicon":"%s/o.png","votes":99},{"name":"Radio Example","favicon":"%s/fav.png","votes":10}]`, srv.URL, srv.URL)
		case r.URL.Path == "/fav.png":
			_, _ = w.Write(pngBytes(t, 10, 10))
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); _, _ = w.Write([]byte("[]")) }))
	defer srv.Close()
	f := New(t.TempDir(), srv.Client(), srv.URL)
	f.Logo("k", "Radio Example", "", func(string) { t.Error("unexpected hit") })
	waitDone(t, f, "k")
	n := hits.Load()
	if p := f.Logo("k", "Radio Example", "", nil); p != "" || hits.Load() != n {
		t.Fatal("miss not cached")
	}
}

// A miss stored before the name was cleaned the way it is now must not hide the
// logo until it expires.
func TestMissForOtherNameRetried(t *testing.T) {
	s := newStub(t, func(q url.Values) []map[string]any {
		if q.Get("countrycode") == "NL" {
			return named("Example Radio")
		}
		return nil
	})
	f := New(t.TempDir(), s.srv.Client(), s.srv.URL)
	f.cache["k"] = entry{MissUntil: time.Now().Add(time.Hour).Unix()}
	select {
	case <-found(f, "k", "[NL] EXAMPLE RADIO NL", ""):
	case <-time.After(3 * time.Second):
		t.Fatal("no hit")
	}
}

func TestLogoRejectsBadImages(t *testing.T) {
	for name, body := range map[string][]byte{
		"html": []byte("<html>nope</html>"),
		"big":  append(pngBytes(t, 10, 10), make([]byte, 2<<20)...),
		"huge": pngBytes(t, 5000, 5000),
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(body) }))
			defer srv.Close()
			f := New(t.TempDir(), srv.Client(), srv.URL+"/none") // API path 404s
			f.Logo("k", "Radio Example", srv.URL+"/l.png", nil)
			waitDone(t, f, "k")
			f.mu.Lock()
			e := f.cache["k"]
			f.mu.Unlock()
			if e.Path != "" || e.MissUntil == 0 {
				t.Fatalf("entry = %+v, want a miss", e)
			}
		})
	}
}

// stub serves canned results per name query and records every request.
type stub struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []url.Values
	favs []string
}

func (s *stub) downloads() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.favs...)
}

func newStub(t *testing.T, results func(q url.Values) []map[string]any) *stub {
	t.Helper()
	s := &stub{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fav.png" {
			s.mu.Lock()
			s.favs = append(s.favs, r.URL.Query().Get("n"))
			s.mu.Unlock()
			_, _ = w.Write(pngBytes(t, 10, 10))
			return
		}
		q := r.URL.Query()
		s.mu.Lock()
		s.reqs = append(s.reqs, q)
		s.mu.Unlock()
		res := results(q)
		for _, m := range res {
			m["favicon"] = s.srv.URL + "/fav.png?n=" + url.QueryEscape(m["name"].(string))
		}
		_ = json.NewEncoder(w).Encode(res)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *stub) requests() []url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]url.Values(nil), s.reqs...)
}

// lookup runs one lookup and reports whether it hit.
func (s *stub) lookup(t *testing.T, name string) bool {
	t.Helper()
	f := New(t.TempDir(), s.srv.Client(), s.srv.URL)
	f.Logo("k", name, "", nil)
	waitDone(t, f, "k")
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cache["k"].Path != "" // record() ran, so this is final
}

func named(names ...string) []map[string]any {
	var out []map[string]any
	for _, n := range names {
		out = append(out, map[string]any{"name": n})
	}
	return out
}

func TestMatchExactBeatsPrefix(t *testing.T) {
	s := newStub(t, func(url.Values) []map[string]any { return named("Example FM Hits", "Example FM") })
	if !s.lookup(t, "Example FM") {
		t.Fatal("no hit")
	}
	if got := s.downloads(); len(got) != 1 || got[0] != "Example FM" {
		t.Fatalf("downloaded %v, want only the exact match", got)
	}
}

func TestNoShortCodeFalseHit(t *testing.T) {
	s := newStub(t, func(url.Values) []map[string]any { return named("Other Radio 3") })
	if s.lookup(t, "ABC 3") {
		t.Fatal("unexpected hit")
	}
}

func TestShortenToParent(t *testing.T) {
	s := newStub(t, func(q url.Values) []map[string]any {
		if q.Get("name") == "Example Land" {
			return named("Example Land")
		}
		return nil
	})
	if !s.lookup(t, "Example Land Studio Town") {
		t.Fatal("no hit")
	}
	if n := len(s.requests()); n != 3 {
		t.Fatalf("%d requests, want 3", n)
	}
}

func TestShortenedNeedsExact(t *testing.T) {
	s := newStub(t, func(q url.Values) []map[string]any {
		if q.Get("name") == "Hit Example" {
			return named("Hit Example Max")
		}
		return nil
	})
	if s.lookup(t, "Hit Example Gold") {
		t.Fatal("unexpected hit")
	}
}

func TestFullNameAcceptsPrefix(t *testing.T) {
	s := newStub(t, func(url.Values) []map[string]any { return named("Example FM Hits") })
	if !s.lookup(t, "Example FM") {
		t.Fatal("no hit")
	}
}

func TestCountryMissSearchesWorldwide(t *testing.T) {
	s := newStub(t, func(q url.Values) []map[string]any {
		if q.Get("countrycode") != "" {
			return nil
		}
		return named("Example")
	})
	if !s.lookup(t, "UK Example") {
		t.Fatal("no hit")
	}
	reqs := s.requests()
	if len(reqs) != 2 || reqs[0].Get("countrycode") != "GB" || reqs[1].Get("countrycode") != "" {
		t.Fatalf("requests %v", reqs)
	}
}

func TestFakeCodeNotSent(t *testing.T) {
	s := newStub(t, func(url.Values) []map[string]any { return nil })
	s.lookup(t, "XXYZ | Example")
	for _, q := range s.requests() {
		if q.Has("countrycode") {
			t.Fatalf("countrycode sent: %v", q)
		}
	}
}

// Radio Browser searches for literal text, so these only match through the
// country's list.
func TestCountryMatchIsTolerant(t *testing.T) {
	s := newStub(t, func(q url.Values) []map[string]any {
		if q.Get("countrycode") != "NL" {
			return nil
		}
		return named("Example 10 Hits", "X-Ample", "Radio 5xx", "Example 2", "Radio 10", "Sample FM")
	})
	for in, want := range map[string]string{
		"[NL] XAMPLE NL":       "X-Ample",
		"[NL] RADIO5XX NL":     "Radio 5xx",
		"[NL] 5XX NL":          "Radio 5xx",
		"[NL] SAMPLE RADIO NL": "Sample FM",
		"[NL] EXAMPLE FM 2":    "Example 2",
		"[NL] RADIO10":         "Radio 10",
		"[NL] SAMPLE FM HD":    "Sample FM",
		"[NL] 10 FM":           "", // "10" alone says too little
		"[NL] EXAMPLE 3":       "",
		"[NL] RADIO":           "Radio 5xx",
	} {
		before := len(s.downloads())
		hit := s.lookup(t, in)
		got := s.downloads()[before:]
		if hit != (want != "") || (hit && got[0] != want) {
			t.Errorf("%q: hit %v, downloaded %v, want %q", in, hit, got, want)
		}
	}
}

// A favicon that is not a usable image moves on to the next matching station.
func TestNextStationWhenLogoFails(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.png":
			_, _ = w.Write(pngBytes(t, 10, 10))
		case "/bad.svg":
			_, _ = w.Write([]byte("<svg/>"))
		default:
			_, _ = fmt.Fprintf(w, `[{"name":"Example","favicon":"%s/bad.svg"},{"name":"Example","favicon":"%s/ok.png"}]`, srv.URL, srv.URL)
		}
	}))
	defer srv.Close()
	f := New(t.TempDir(), srv.Client(), srv.URL)
	if _, ok := f.fromRadioBrowser("NL| Example"); !ok {
		t.Fatal("no hit")
	}
}

func TestHeaderSkipped(t *testing.T) {
	s := newStub(t, func(url.Values) []map[string]any { return nil })
	f := New(t.TempDir(), s.srv.Client(), s.srv.URL)
	if f.Logo("k", "##### X #####", "", func(string) { t.Error("hit") }) != "" {
		t.Fatal("path for header")
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(s.requests()); n != 0 {
		t.Fatalf("%d requests", n)
	}
}

func TestCountryListFetchedOnce(t *testing.T) {
	s := newStub(t, func(url.Values) []map[string]any { return nil })
	if s.lookup(t, "NL Example Land Studio Town") {
		t.Fatal("unexpected hit")
	}
	// the country's list once, then 4, 3 and 2 words worldwide
	reqs := s.requests()
	want := []string{"NL", "", "", ""}
	if len(reqs) != len(want) {
		t.Fatalf("%d requests, want %d: %v", len(reqs), len(want), reqs)
	}
	for i, r := range reqs {
		if r.Get("countrycode") != want[i] {
			t.Errorf("request %d countrycode %q, want %q", i, r.Get("countrycode"), want[i])
		}
	}
}

// preferLookup runs one lookup with the stub as both Radio Browser (hit or
// miss) and provider, and returns which logos were downloaded.
func preferLookup(t *testing.T, prefer, rbHit bool) []string {
	t.Helper()
	s := newStub(t, func(url.Values) []map[string]any {
		if rbHit {
			return named("Radio Example")
		}
		return nil
	})
	f := New(t.TempDir(), s.srv.Client(), s.srv.URL)
	f.PreferRadioBrowser = prefer
	key := "k"
	if prefer {
		key = "rb:k"
	}
	f.Logo("k", "Radio Example", s.srv.URL+"/fav.png?n=provider", nil)
	waitDone(t, f, key)
	return s.downloads()
}

func TestPreferRadioBrowserHit(t *testing.T) {
	if got := preferLookup(t, true, true); len(got) != 1 || got[0] != "Radio Example" {
		t.Fatalf("downloads %v, want only the Radio Browser logo", got)
	}
}

func TestPreferRadioBrowserMissFallsBackToProvider(t *testing.T) {
	if got := preferLookup(t, true, false); len(got) != 1 || got[0] != "provider" {
		t.Fatalf("downloads %v, want the provider logo", got)
	}
}

func TestDefaultModeProviderFirst(t *testing.T) {
	if got := preferLookup(t, false, true); len(got) != 1 || got[0] != "provider" {
		t.Fatalf("downloads %v, want the provider logo", got)
	}
}

func TestPreferModeUsesSeparateCacheKey(t *testing.T) {
	s := newStub(t, func(url.Values) []map[string]any { return named("Radio Example") })
	provider := s.srv.URL + "/fav.png?n=provider"
	dir := t.TempDir()
	f := New(dir, s.srv.Client(), s.srv.URL)
	f.Logo("k", "Radio Example", provider, nil)
	waitDone(t, f, "k")
	def := f.Logo("k", "Radio Example", "", nil)
	if def == "" {
		t.Fatal("default entry missing")
	}
	// same dir, prefer mode: the default entry must not satisfy it
	g := New(dir, s.srv.Client(), s.srv.URL)
	g.PreferRadioBrowser = true
	if p := g.Logo("k", "Radio Example", provider, nil); p != "" {
		t.Fatalf("prefer mode reused the default entry %q", p)
	}
	waitDone(t, g, "rb:k")
	if p := g.Logo("k", "Radio Example", "", nil); p == "" || p == def {
		t.Fatalf("prefer path %q, default %q", p, def)
	}
	// flipping back still finds the default entry
	h := New(dir, s.srv.Client(), s.srv.URL)
	if p := h.Logo("k", "x", "", nil); p != def {
		t.Fatalf("default after flip = %q, want %q", p, def)
	}
}
