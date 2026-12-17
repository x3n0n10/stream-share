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
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucasduport/stream-share/pkg/filter"
	"github.com/lucasduport/stream-share/pkg/types"
)

// vodTestFile is the fake provider's movie and episode file.
var vodTestFile = strings.Repeat("0123456789", 1000)

func (e *shareEnv) vodShare(t *testing.T, vodType, id, seriesID string) *types.LiveShare {
	t.Helper()
	now := time.Now()
	sh, _, err := e.c.createShare(&types.LiveShare{Kind: types.ShareKindVOD, VodType: vodType, StreamID: id, CreatedBy: "lucas", Guest: "Paul"},
		seriesID, now, now.Add(24*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	return sh
}

// The title and extension of a VOD share come from the catalog; unknown,
// filtered and malformed requests are refused.
func TestVODShareCreation(t *testing.T) {
	forEachCatalogStorage(t, func(t *testing.T, storage string) {
		rules := filter.Config{Movie: filter.Patterns{Group: `^A\|`}}
		e := shareTestServer(t, 1, &rules)
		e.c.CatalogStorage = storage
		now := time.Now()
		create := func(vodType, id, seriesID string, end time.Time) (*types.LiveShare, int, error) {
			return e.c.createShare(&types.LiveShare{Kind: types.ShareKindVOD, VodType: vodType, StreamID: id, CreatedBy: "lucas", Title: "Spoofed", Ext: ".exe"},
				seriesID, now, end, now)
		}
		day := now.Add(24 * time.Hour)
		cases := []struct {
			name, vodType, id, seriesID string
			end                         time.Time
			code                        int
		}{
			{"bad type", "show", "501", "", day, http.StatusBadRequest},
			{"too long", "movie", "501", "", now.Add(31 * 24 * time.Hour), http.StatusBadRequest},
			{"unknown movie", "movie", "999", "", day, http.StatusNotFound},
			{"filtered movie", "movie", "502", "", day, http.StatusForbidden},
			{"episode without series", "series", "701", "", day, http.StatusBadRequest},
			{"unknown episode", "series", "799", "70", day, http.StatusNotFound},
		}
		for _, tc := range cases {
			if _, code, err := create(tc.vodType, tc.id, tc.seriesID, tc.end); err == nil || code != tc.code {
				t.Errorf("%s: code=%d err=%v, want %d", tc.name, code, err, tc.code)
			}
		}
		movie, _, err := create("movie", "501", "", now.Add(30*24*time.Hour))
		if err != nil || movie.Title != "A| Some Film" || movie.Ext != ".mkv" || movie.Kind != types.ShareKindVOD {
			t.Fatalf("movie share: %+v %v", movie, err)
		}
		ep, _, err := create("series", "701", "70", day)
		if err != nil || ep.Title != formatEpisodeTitle("Some Show", 1, 2, "Pilot") || ep.Ext != ".mkv" {
			t.Fatalf("episode share: %+v %v", ep, err)
		}
	})
}

// A VOD share's playlist points at its file, which plays inline with Range
// support; the other kind's route does not know the token.
func TestVODShareServes(t *testing.T) {
	e := shareTestServer(t, 1, nil)
	sh := e.vodShare(t, "movie", "501", "")
	base := e.front.URL + "/share/" + sh.Token

	code, _, body := getBody(t, base+".m3u")
	if code != http.StatusOK || !strings.Contains(body, "/share/"+sh.Token+"/vod") || !strings.Contains(body, ",A| Some Film") {
		t.Fatalf("playlist: %d %q", code, body)
	}
	if code, _, _ := getBody(t, base+"/live.ts"); code != http.StatusNotFound {
		t.Fatalf("live route on a VOD share: %d", code)
	}
	live := e.share(t, "101", time.Now(), time.Now().Add(time.Hour))
	if code, _, _ := getBody(t, e.front.URL+"/share/"+live.Token+"/vod"); code != http.StatusNotFound {
		t.Fatalf("vod route on a live share: %d", code)
	}

	req, _ := http.NewRequest(http.MethodGet, base+"/vod", nil)
	req.Header.Set("Range", "bytes=10-19")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "inline;") ||
		!strings.Contains(resp.Header.Get("Content-Disposition"), ".mkv") {
		t.Fatalf("vod range: %d %q", resp.StatusCode, resp.Header.Get("Content-Disposition"))
	}
	if name := displayNameFor(shareIdentity(sh.Token), nil); name != "lucas (share: Paul)" {
		t.Fatalf("display name = %q", name)
	}

	e.c.revokeLiveShare(sh.Token)
	if code, _, _ := getBody(t, base+"/vod"); code != http.StatusGone {
		t.Fatalf("revoked: %d", code)
	}
}

// With the household on the only provider connection, a VOD share is told to
// come back later instead of taking it.
func TestVODShareBusyWhileHouseholdHoldsTheConnection(t *testing.T) {
	e := shareTestServer(t, 1, nil)
	sh := e.vodShare(t, "movie", "501", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	code, mine, _ := watch(t, ctx, e.front.URL+"/household/101")
	if code != http.StatusOK || !eventually(3*time.Second, func() bool { return atomic.LoadInt64(mine) > 0 }) {
		t.Fatalf("household stream: %d", code)
	}
	code, _, body := getBody(t, e.front.URL+"/share/"+sh.Token+"/vod")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "busy") {
		t.Fatalf("vod share while household holds the slot: %d %q", code, body)
	}
}

// A device is one address: its parallel connections count once.
func TestShareDevicesCountByAddress(t *testing.T) {
	s := newShareStore()
	for i := 0; i < 5; i++ {
		if !s.acquireConn("t", "10.0.0.1") {
			t.Fatal("one device may open several connections")
		}
	}
	if !s.acquireConn("t", "10.0.0.2") || !s.acquireConn("t", "10.0.0.3") {
		t.Fatal("second and third devices are allowed")
	}
	if s.acquireConn("t", "10.0.0.4") {
		t.Fatal("a fourth device is over the limit")
	}
	s.releaseConn("t", "10.0.0.3")
	if !s.acquireConn("t", "10.0.0.4") {
		t.Fatal("a freed device makes room")
	}
	for i := 0; i < 5; i++ {
		s.releaseConn("t", "10.0.0.1")
	}
	s.releaseConn("t", "10.0.0.2")
	s.releaseConn("t", "10.0.0.4")
	if len(s.conns) != 0 {
		t.Fatalf("conns not cleaned up: %v", s.conns)
	}
}
