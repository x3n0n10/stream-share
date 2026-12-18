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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Provider fields that are null or missing reach clients as "", never as the
// literal "<nil>".
func TestVODSearchNilFieldsAreEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("action") {
		case "get_vod_streams":
			_, _ = w.Write([]byte(`[{"stream_id":"7","name":"Some Film","rating":null,"duration":null,"category_name":null}]`))
		case "get_series":
			_, _ = w.Write([]byte(`[{"series_id":"70","name":"Some Show","genre":null,"releaseDate":null}]`))
		case "get_series_info":
			_, _ = w.Write([]byte(`{"info":{"name":"Some Show"},"episodes":{"1":[` +
				`{"id":"701","episode_num":1,"season":1,"title":null,"info":{"duration":null,"rating":null}}]}}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(srv.Close)
	c := playerAPITestConfig(srv.URL)

	movies, err := c.searchXtreamMovies("some film")
	if err != nil {
		t.Fatal(err)
	}
	series, err := c.searchXtreamSeries("some show")
	if err != nil {
		t.Fatal(err)
	}
	if len(movies) == 0 || len(series) == 0 {
		t.Fatalf("want results, got %d movies and %d series", len(movies), len(series))
	}
	b, _ := json.Marshal(append(movies, series...))
	if strings.Contains(string(b), `\u003cnil\u003e`) {
		t.Fatalf("results leak <nil>: %s", b)
	}
}
