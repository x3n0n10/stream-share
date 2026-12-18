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

// VOD share links: a share link (see live_shares.go) to one movie or episode.
// Same window, revocation, guest identity and device limit as live; the file
// is served like a /download link (local cache first, else from the cache
// download it starts), inline so a browser or player plays it.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lucasduport/stream-share/pkg/filter"
	"github.com/lucasduport/stream-share/pkg/provider"
	"github.com/lucasduport/stream-share/pkg/types"
	"github.com/lucasduport/stream-share/pkg/utils"
	xtreamapi "github.com/lucasduport/stream-share/pkg/xtream"
)

// vodExtRe is what a catalog container extension may be: it ends up in the
// provider URL and the cache file name.
var vodExtRe = regexp.MustCompile(`^[a-z0-9]{1,5}$`)

// vodExt returns ".<ext>" for a catalog container extension, or the type's
// default when it is missing or unusable.
func vodExt(raw interface{}, basePath string) string {
	ext := strings.ToLower(strings.TrimPrefix(catalogString(raw), "."))
	if !vodExtRe.MatchString(ext) {
		return defaultVODExt(basePath)
	}
	return "." + ext
}

// vodShareItem looks up a movie (in get_vod_streams) or an episode (in its
// series' get_series_info) for a new share link: its display title and
// extension. Unknown items are 404, items players are not offered 403.
func (c *Config) vodShareItem(vodType, streamID, seriesID string) (title, ext string, code int, err error) {
	if vodType == "movie" {
		resp, err := c.getCachedVODCatalog()
		if err != nil {
			return "", "", http.StatusBadGateway, fmt.Errorf("movie catalogue unavailable: %w", err)
		}
		m := findCatalogEntry(resp, "stream_id", streamID)
		if m == nil {
			return "", "", http.StatusNotFound, fmt.Errorf("unknown movie %s", streamID)
		}
		if c.catalogFilter.ActiveFor(filter.Movie) && !c.keepCatalogEntry(filter.Movie, m, c.categoryNames("get_vod_categories")) {
			return "", "", http.StatusForbidden, fmt.Errorf("this movie is not offered to players")
		}
		return catalogString(m["name"]), vodExt(m["container_extension"], "movie"), http.StatusOK, nil
	}

	if seriesID == "" || !isValidStreamID(seriesID) {
		return "", "", http.StatusBadRequest, fmt.Errorf("series_id is required for an episode")
	}
	resp, err := c.getCachedSeriesCatalog()
	if err != nil {
		return "", "", http.StatusBadGateway, fmt.Errorf("series catalogue unavailable: %w", err)
	}
	s := findCatalogEntry(resp, "series_id", seriesID)
	if s == nil {
		return "", "", http.StatusNotFound, fmt.Errorf("unknown series %s", seriesID)
	}
	if c.catalogFilter.ActiveFor(filter.Series) && !c.keepCatalogEntry(filter.Series, s, c.categoryNames("get_series_categories")) {
		return "", "", http.StatusForbidden, fmt.Errorf("this series is not offered to players")
	}
	cli, err := xtreamapi.New(c.XtreamUser.String(), c.XtreamPassword.String(), c.XtreamBaseURL, utils.GetIPTVUserAgent())
	if err != nil {
		return "", "", http.StatusBadGateway, err
	}
	info, _, _, err := cli.Action(c.ProxyConfig, "get_series_info", url.Values{"series_id": {seriesID}})
	if err != nil {
		return "", "", http.StatusBadGateway, fmt.Errorf("series info unavailable: %w", err)
	}
	im, _ := info.(map[string]interface{})
	seasons, _ := im["episodes"].(map[string]interface{})
	want := normalizeStreamID(streamID)
	for _, epsV := range seasons {
		eps, _ := epsV.([]interface{})
		for _, e := range eps {
			em, ok := e.(map[string]interface{})
			if !ok || normalizeStreamID(catalogString(firstNonEmpty(em["id"], em["stream_id"]))) != want {
				continue
			}
			title := formatEpisodeTitle(catalogString(s["name"]), toInt(em["season"]), toInt(em["episode_num"]), catalogString(em["title"]))
			return title, vodExt(em["container_extension"], "series"), http.StatusOK, nil
		}
	}
	return "", "", http.StatusNotFound, fmt.Errorf("unknown episode %s in series %s", streamID, seriesID)
}

// findCatalogEntry returns the catalog entry whose key field is id.
func findCatalogEntry(resp interface{}, key, id string) map[string]interface{} {
	id = normalizeStreamID(id)
	var found map[string]interface{}
	err := catalogStoreOf(resp).each(func(m map[string]interface{}) bool {
		if catalogString(m[key]) == id {
			found = m
		}
		return found == nil
	})
	if err != nil && found == nil {
		warnCatalogRead(key, err)
	}
	return found
}

// handleShareVOD GET /share/:token/vod — the shared movie or episode, with
// Range support. A device is a client IP, so a player's parallel Range
// requests count once against shareMaxDevices.
func (c *Config) handleShareVOD(ctx *gin.Context) {
	sh, ok := c.shareFromRequest(ctx, types.ShareKindVOD)
	if !ok {
		return
	}
	release, ok := c.admitShareViewer(ctx, sh, ctx.ClientIP())
	if !ok {
		return
	}
	defer release()
	identity := c.registerShareViewer(ctx, sh)
	defer c.registerVODView(identity, sh.StreamID, sh.VodType, sh.Title)()
	upstream, err := url.Parse(c.providerStreamURL(sh.VodType, sh.StreamID+sh.Ext))
	if err != nil {
		ctx.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	c.serveVODFile(ctx, vodFile{id: sh.StreamID + sh.Ext, basePath: sh.VodType, title: sh.Title, upstream: upstream, share: true})
}

// vodFile is a movie or episode to serve: id is the stream id with its
// extension when known, upstream its provider URL. attachment asks the browser
// to save it (a download) rather than play it (a share link); share serves a
// share link guest, in the provider.Share class.
type vodFile struct {
	id, basePath, title string
	upstream            *url.URL
	attachment, share   bool
}

// serveVODFile serves f from the local cache, else (VOD caching on) from its
// cache download, started or joined, else by proxying the provider.
func (c *Config) serveVODFile(ctx *gin.Context, f vodFile) {
	idRaw := strings.TrimSuffix(f.id, path.Ext(f.id))
	name := sanitiseFilename(f.title)
	ext := strings.ToLower(path.Ext(f.upstream.Path))
	if ext == "" {
		ext = ".mp4"
	}
	if !f.attachment {
		ctx.Header("Content-Disposition", fmt.Sprintf(`inline; filename="%s%s"`, name, ext))
	}
	busy := func() bool {
		if f.share && !c.providerSlots.WouldGrant(provider.Share) {
			ctx.String(http.StatusServiceUnavailable, "This is busy right now, try again later.\n")
			return true
		}
		return false
	}

	if c.db != nil && f.id != "" {
		if entry := c.cachedVODEntry(idRaw); entry != nil {
			file := entry.FilePath
			utils.InfoLog("VOD via cache for %s -> %s", c.vodLabel(f.id), file)
			ext := strings.ToLower(path.Ext(file))
			if ext == "" {
				ext = ".mp4"
			}
			c.touchVODCache(idRaw)
			serveLocalFileRange(ctx, file, contentTypeForPath(file), name+ext, f.attachment)
			return
		}

		// Cache miss: when VOD caching is enabled, start (or join) the
		// background download and serve this request from it, so future
		// requests serve from local disk and this one opens no second provider
		// connection. This realizes the "always cache" policy.
		if c.VODCacheEnabled {
			if _, running := c.inProgressDownloads.Load(idRaw); !running && busy() {
				return
			}
			upstream, dest, _ := c.resolveVODTarget(f.basePath, "", f.id, false)
			expires := time.Now().Add(7 * 24 * time.Hour)
			dl := c.startBackgroundDownload(upstream, dest, idRaw, f.basePath, expires, nil)
			c.serveVODDownload(ctx, dl, vodCachedLabel(idRaw), name+path.Ext(dest), f.attachment, f.share)
			return
		}
	}

	// Fallback: proxy the provider.
	if f.attachment {
		ctx.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s%s"`, name, ext))
	}
	if f.share {
		if busy() {
			return
		}
		// Hold a Share slot for the transfer; the household taking it back
		// ends this request.
		reqCtx, cancel := context.WithCancel(ctx.Request.Context())
		defer cancel()
		lease, err := c.providerSlots.AcquireClass(reqCtx, "share of "+c.vodLabel(f.id), func() provider.Class { return provider.Share })
		if err != nil {
			return
		}
		defer lease.Release()
		go func() {
			select {
			case <-lease.Preempted():
				cancel()
			case <-reqCtx.Done():
			}
		}()
		ctx.Request = ctx.Request.WithContext(reqCtx)
	}
	c.stream(ctx, f.upstream)
}
