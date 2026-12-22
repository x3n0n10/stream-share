package radiologo

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lucasduport/stream-share/pkg/utils"
)

const (
	cacheFile = "radiologo.json"
	maxBytes  = 1 << 20
	maxDim    = 4096
	missTTL   = 7 * 24 * time.Hour
	mirrorDNS = "all.api.radio-browser.info"
)

type entry struct {
	Path      string `json:"path,omitempty"`
	MissUntil int64  `json:"miss_until,omitempty"` // unix seconds
}

// Finder looks stations' logos up in the background and caches the result.
type Finder struct {
	dir     string
	client  *http.Client
	mu      sync.Mutex
	writeMu sync.Mutex // orders cache-file writes so an older snapshot cannot win
	cache   map[string]entry
	running map[string]bool
	base    string // Radio Browser base URL; "" = resolve a mirror
	fixed   bool   // base was given, never re-resolve

	// PreferRadioBrowser looks in Radio Browser first and uses the provider's
	// icon only as a fallback. Set it before the first Logo call; results are
	// cached under an "rb:" key so flipping it keeps both sets of entries.
	PreferRadioBrowser bool
}

// New loads the cache in dir. apiBase "" resolves a Radio Browser mirror once
// and reuses it until a request fails.
func New(dir string, client *http.Client, apiBase string) *Finder {
	if client == nil {
		client = &http.Client{} // get() applies the per-request timeout
	}
	f := &Finder{dir: dir, client: client, cache: map[string]entry{}, running: map[string]bool{}, base: apiBase, fixed: apiBase != ""}
	if b, err := os.ReadFile(filepath.Join(dir, cacheFile)); err == nil {
		_ = json.Unmarshal(b, &f.cache)
	}
	return f
}

// Logo returns the cached logo path ("" if none yet) and never blocks. With no
// usable cache entry it starts one background lookup per key and calls onFound
// (may be nil) on a hit.
func (f *Finder) Logo(key, name, providerURL string, onFound func(path string)) string {
	if strings.HasPrefix(strings.TrimSpace(name), "#") { // category header
		return ""
	}
	if f.PreferRadioBrowser {
		key = "rb:" + key
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	e := f.cache[key]
	if e.Path != "" {
		return e.Path
	}
	if time.Now().Unix() < e.MissUntil || f.running[key] {
		return ""
	}
	f.running[key] = true
	go f.lookup(key, name, providerURL, onFound)
	return ""
}

func (f *Finder) lookup(key, name, providerURL string, onFound func(string)) {
	first := func() ([]byte, bool) { return f.download(providerURL) }
	second := func() ([]byte, bool) { return f.fromRadioBrowser(name) }
	if f.PreferRadioBrowser {
		first, second = second, first
	}
	img, ok := first()
	if !ok {
		img, ok = second()
	}
	path := ""
	if ok {
		sum := sha1.Sum([]byte(key))
		path = filepath.Join(f.dir, hex.EncodeToString(sum[:])+".img")
		if err := writeAtomic(path, img); err != nil {
			utils.WarnLog("Radio logo: cannot store %s (%v)", path, err)
			path = ""
		}
	}
	if path != "" {
		f.record(key, entry{Path: path})
	} else {
		f.record(key, entry{MissUntil: time.Now().Add(missTTL).Unix()})
	}
	if path != "" && onFound != nil {
		onFound(path)
	}
}

// record stores a lookup result, frees the key and rewrites the cache file.
func (f *Finder) record(key string, e entry) {
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	f.mu.Lock()
	delete(f.running, key)
	f.cache[key] = e
	data, _ := json.Marshal(f.cache)
	f.mu.Unlock()
	if err := writeAtomic(filepath.Join(f.dir, cacheFile), data); err != nil {
		utils.WarnLog("Radio logo: cannot store the cache (%v)", err)
	}
}

func writeAtomic(path string, data []byte) error {
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

func (f *Finder) get(rawURL string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "stream-share")
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = errors.New("too large")
	}
	return b, err
}

// download fetches an image and checks size, format and dimensions.
func (f *Finder) download(u string) ([]byte, bool) {
	if u == "" {
		return nil, false
	}
	b, err := f.get(u, maxBytes)
	if err != nil {
		return nil, false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width > maxDim || cfg.Height > maxDim || cfg.Width == 0 || cfg.Height == 0 {
		return nil, false
	}
	return b, true
}

func (f *Finder) apiBase() string {
	f.mu.Lock()
	base := f.base
	f.mu.Unlock()
	if base != "" {
		return base
	}
	base = "https://" + resolveMirror() // outside the lock: DNS may be slow
	f.mu.Lock()
	f.base = base
	f.mu.Unlock()
	return base
}

// resolveMirror picks one mirror host; the IP is reverse-looked-up because the
// TLS certificate is issued for the host name.
func resolveMirror() string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if ips, err := net.DefaultResolver.LookupHost(ctx, mirrorDNS); err == nil && len(ips) > 0 {
		if names, err := net.DefaultResolver.LookupAddr(ctx, ips[0]); err == nil && len(names) > 0 {
			return strings.TrimSuffix(names[0], ".")
		}
	}
	return mirrorDNS
}

// search queries Radio Browser once and keeps the results that have a
// favicon. ok is false when the request failed.
func (f *Finder) search(q, country string) (results []station, ok bool) {
	v := url.Values{"name": {q}, "hidebroken": {"true"}, "order": {"votes"}, "reverse": {"true"}, "limit": {"10"}}
	if country != "" {
		v.Set("countrycode", country)
	}
	b, err := f.get(f.apiBase()+"/json/stations/search?"+v.Encode(), 4*maxBytes)
	if err != nil {
		if !f.fixed { // mirror may be down: re-resolve next time
			f.mu.Lock()
			f.base = ""
			f.mu.Unlock()
		}
		return nil, false
	}
	var all []station
	if json.Unmarshal(b, &all) != nil {
		return nil, false
	}
	for _, s := range all {
		if s.Favicon != "" {
			results = append(results, s)
		}
	}
	return results, true
}

// fromRadioBrowser tries the full cleaned name (exact or prefix match), then
// shortens it one word at a time down to 2 words (exact match only). A country
// hint is used for the first query only: if it finds nothing, the full name is
// retried without it and so are all shortened levels.
func (f *Finder) fromRadioBrowser(name string) ([]byte, bool) {
	clean, code := CleanName(name)
	words := strings.Fields(clean)
	countries := []string{""}
	if cc := countryHint(code); cc != "" {
		countries = []string{cc, ""}
	}
	lo := min(2, len(words))
	for n := len(words); n >= lo && n > 0; n-- {
		q := strings.Join(words[:n], " ")
		for _, cc := range countries {
			results, ok := f.search(q, cc)
			if !ok {
				return nil, false
			}
			if s := pick(q, results, n == len(words)); s != nil {
				if img, ok := f.download(s.Favicon); ok {
					return img, true
				}
			}
		}
		countries = []string{""}
	}
	return nil, false
}
