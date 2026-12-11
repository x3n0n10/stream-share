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
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/lucasduport/stream-share/pkg/config"
)

func TestParseQueryTokens(t *testing.T) {
	cases := []struct {
		q           string
		wantTokens  []string
		wantSeason  int
		wantEpisode int
	}{
		{"the office s02e04", []string{"the", "office"}, 2, 4},
		{"the office s2e4", []string{"the", "office"}, 2, 4},
		{"the office s02 e04", []string{"the", "office"}, 2, 4},
		{"inception", []string{"inception"}, 0, 0},
		{"  spaced  query  ", []string{"spaced", "query"}, 0, 0},
		{"", nil, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.q, func(t *testing.T) {
			tokens, season, episode := parseQueryTokens(tc.q)
			if season != tc.wantSeason {
				t.Errorf("season = %d, want %d", season, tc.wantSeason)
			}
			if episode != tc.wantEpisode {
				t.Errorf("episode = %d, want %d", episode, tc.wantEpisode)
			}
			if len(tokens) != len(tc.wantTokens) {
				t.Fatalf("tokens = %v, want %v", tokens, tc.wantTokens)
			}
			for i := range tokens {
				if tokens[i] != tc.wantTokens[i] {
					t.Errorf("token[%d] = %q, want %q", i, tokens[i], tc.wantTokens[i])
				}
			}
		})
	}
}

func TestAllTokensIn(t *testing.T) {
	if !allTokensIn([]string{"office", "s02"}, "The Office S02") {
		t.Error("expected match (case-insensitive)")
	}
	if allTokensIn([]string{"office", "s03"}, "The Office S02") {
		t.Error("expected no match")
	}
	if !allTokensIn(nil, "anything") {
		t.Error("empty tokens should match anything")
	}
}

func TestToInt(t *testing.T) {
	cases := []struct {
		in   interface{}
		want int
	}{
		{42, 42},
		{int64(7), 7},
		{float64(3.9), 3},
		{"15", 15},
		{nil, 0},
		{"abc", 0},
	}
	for _, tc := range cases {
		if got := toInt(tc.in); got != tc.want {
			t.Errorf("toInt(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestRefreshVODM3UEscapesCredentials(t *testing.T) {
	t.Setenv("CACHE_FOLDER", t.TempDir())
	var got string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query().Get("password")
		_, _ = w.Write([]byte("#EXTM3U\n"))
	}))
	defer up.Close()
	c := &Config{ProxyConfig: &config.ProxyConfig{XtreamBaseURL: up.URL, XtreamUser: "u", XtreamPassword: "a&b#c+d"}}
	if err := c.refreshVODM3U(filepath.Join(t.TempDir(), "vod.m3u")); err != nil {
		t.Fatal(err)
	}
	if got != "a&b#c+d" {
		t.Errorf("provider received password %q", got)
	}
}

func TestSearchXtreamMoviesNilFieldsAreEmpty(t *testing.T) {
	invalidateCatalogCache()
	c := &Config{ProxyConfig: &config.ProxyConfig{XtreamBaseURL: "http://example.com", XtreamUser: "u"}}
	storeCachedCatalog(c.catalogKey("get_vod_streams"), []interface{}{
		map[string]interface{}{"name": "Movie", "stream_id": "7", "rating": nil, "duration": nil, "category_name": nil, "releaseDate": nil},
		map[string]interface{}{"name": "Movie Two", "stream_id": "8"},
	})
	res, err := c.searchXtreamMovies("movie")
	if err != nil || len(res) != 2 {
		t.Fatalf("res=%v err=%v", res, err)
	}
	for _, r := range res {
		if r.Rating != "" || r.Duration != "" || r.Category != "" || r.Year != "" {
			t.Errorf("nil leaked into %+v", r)
		}
	}
}
