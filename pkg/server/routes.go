/*
 * stream-share is a project to efficiently share the use of an IPTV service.
 * Copyright (C) 2025  Lucas Duport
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
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/lucasduport/stream-share/pkg/utils"
)

// routes registers the primary API surface under the configurable custom endpoint.
// It decides between Xtream-backed endpoints and proxified M3U based on config.
func (c *Config) routes(r *gin.RouterGroup) {
	r = r.Group(c.CustomEndpoint)

	// No c.authenticate here: players fetch these links with no way to attach
	// credentials. The seal in the link is the gate (see assetProxy).
	r.GET("/img", c.assetProxy)

	// Xtream service endpoints
	if c.XtreamBaseURL != "" {
		c.xtreamRoutes(r)
		if c.xtreamServesM3U() {
			r.GET("/"+c.M3UFileName, c.failLimitAuth(), c.authenticate, c.xtreamGetAuto)
			// XXX Private need: for external Android app
			r.POST("/"+c.M3UFileName, c.failLimitAuth(), c.authenticate, c.xtreamGetAuto)

			return
		}
	}

	c.m3uRoutes(r)
}

// xtreamServesM3U reports whether M3U_URL is the Xtream account's own get.php,
// in which case the playlist is answered by the Xtream get.php proxy (streamed
// and cached on disk) and the M3U_URL playlist is never served as such — so it
// must not be downloaded and parsed into memory at boot either.
func (c *Config) xtreamServesM3U() bool {
	if c.XtreamBaseURL == "" || c.RemoteURL == nil {
		return false
	}
	q := c.RemoteURL.Query()
	return strings.Contains(c.XtreamBaseURL, c.RemoteURL.Host) &&
		c.XtreamUser.String() == q.Get("username") &&
		c.XtreamPassword.String() == q.Get("password")
}

// xtreamRoutes registers endpoints backed by an Xtream provider.
func (c *Config) xtreamRoutes(r *gin.RouterGroup) {
	getphp := gin.HandlerFunc(c.xtreamGet)
	if c.XtreamGenerateApiGet {
		getphp = c.xtreamApiGet
	}
	r.GET("/get.php", c.failLimitAuth(), c.authenticate, getphp)
	r.POST("/get.php", c.failLimitAuth(), c.authenticate, getphp)
	r.GET("/apiget", c.failLimitAuth(), c.authenticate, c.xtreamApiGet)
	r.GET("/player_api.php", c.failLimitAuth(), c.authenticate, c.xtreamPlayerAPIGET)
	r.POST("/player_api.php", c.failLimitAuth(), c.appAuthenticate, c.xtreamPlayerAPIPOST)
	r.GET("/xmltv.php", c.failLimitAuth(), c.authenticate, c.xtreamXMLTV)
	// These direct stream routes have no c.authenticate middleware: gin's own
	// path matching against the literal XtreamUser/XtreamPassword segments IS
	// the auth check (a request that doesn't have the right credentials in
	// its path never reaches the handler at all). Some clients call these
	// straight away without ever hitting player_api.php first, so
	// recordRecentAuth runs here so these clients count as recently
	// authenticated for the routes guarded by requireRecentAuth.
	r.GET(fmt.Sprintf("/%s/%s/:id", c.XtreamUser.String(), c.XtreamPassword.String()), recordRecentAuth, c.xtreamStreamHandler)
	r.GET(fmt.Sprintf("/live/%s/%s/:id", c.XtreamUser.String(), c.XtreamPassword.String()), recordRecentAuth, c.xtreamStreamLive)
	r.GET(fmt.Sprintf("/timeshift/%s/%s/:duration/:start/:id", c.XtreamUser.String(), c.XtreamPassword.String()), recordRecentAuth, c.xtreamStreamTimeshift)
	r.GET(fmt.Sprintf("/movie/%s/%s/:id", c.XtreamUser.String(), c.XtreamPassword.String()), recordRecentAuth, c.xtreamStreamMovie)
	r.GET(fmt.Sprintf("/series/%s/%s/:id", c.XtreamUser.String(), c.XtreamPassword.String()), recordRecentAuth, c.xtreamStreamSeries)
	r.GET(fmt.Sprintf("/hlsr/:token/%s/%s/:channel/:hash/:chunk", c.XtreamUser.String(), c.XtreamPassword.String()), recordRecentAuth, c.xtreamHlsrStream)
	r.GET("/hls/:token/:chunk", requireRecentAuth, c.xtreamHlsStream)
	r.GET("/play/:token/:type", requireRecentAuth, c.xtreamStreamPlay)
}

// m3uRoutes exposes a proxified, credential-rewritten M3U and its track endpoints.
func (c *Config) m3uRoutes(r *gin.RouterGroup) {
	r.GET("/"+c.M3UFileName, c.failLimitAuth(), c.authenticate, c.getM3U)
	// XXX Private need: for external Android app
	r.POST("/"+c.M3UFileName, c.failLimitAuth(), c.authenticate, c.getM3U)

	if len(c.playlist.Tracks) == 0 {
		return
	}
	// One route for every track, dispatched by index. Registering a route per
	// track cost an allocation and a radix-tree node each, which on a
	// million-track playlist meant minutes of boot and hundreds of MB.
	r.GET(fmt.Sprintf("/%s/%s/%s/:track/*file", c.endpointAntiColision, c.XtreamUser.String(), c.XtreamPassword.String()), recordRecentAuth, c.trackProxy)
}

// trackProxy serves /<anti-collision>/<user>/<pass>/<index>/<file> for the
// proxified M3U: the index selects the track, and the file must be the
// track's own file name (or, for an HLS track, any single segment name).
func (c *Config) trackProxy(ctx *gin.Context) {
	i, err := strconv.Atoi(ctx.Param("track"))
	if err != nil || i < 0 || i >= len(c.playlist.Tracks) {
		ctx.AbortWithStatus(http.StatusNotFound)
		return
	}
	track := &c.playlist.Tracks[i]
	file := strings.TrimPrefix(ctx.Param("file"), "/")
	trackConfig := &Config{ProxyConfig: c.ProxyConfig, track: track, imageSeal: c.imageSeal}
	if strings.HasSuffix(track.URI, ".m3u8") {
		if file == "" || strings.Contains(file, "/") {
			ctx.AbortWithStatus(http.StatusNotFound)
			return
		}
		ctx.Params = append(ctx.Params, gin.Param{Key: "id", Value: file})
		trackConfig.m3u8ReverseProxy(ctx)
		return
	}
	if file != path.Base(track.URI) {
		ctx.AbortWithStatus(http.StatusNotFound)
		return
	}
	trackConfig.reverseProxy(ctx)
}

// addProxyCredentialRoutes registers direct streaming endpoints that accept
// proxy credentials in the path but always use Xtream credentials upstream.
func (c *Config) addProxyCredentialRoutes(router gin.IRoutes) {
	utils.InfoLog("[stream-share] Setting up direct stream routes with proxy credentials")

	// Root level (generic)
	router.GET("/:username/:password/:id", c.failLimitAuth(), c.authWithPathCredentials(), c.xtreamStreamHandler)

	// Live
	router.GET("/live/:username/:password/:id", c.failLimitAuth(), c.authWithPathCredentials(), c.xtreamStreamLive)

	// Movie
	router.GET("/movie/:username/:password/:id", c.failLimitAuth(), c.authWithPathCredentials(), c.xtreamStreamMovie)

	// Series
	router.GET("/series/:username/:password/:id", c.failLimitAuth(), c.authWithPathCredentials(), c.xtreamStreamSeries)

	// Timeshift — routed through xtreamStreamTimeshift which handles local catchup
	router.GET("/timeshift/:username/:password/:duration/:start/:id", c.failLimitAuth(), c.authWithPathCredentials(), c.xtreamStreamTimeshift)

	// Query-style catchup templates (/streaming/timeshift.php?username=..&stream=..)
	router.GET("/streaming/timeshift.php", c.failLimitAuth(), c.timeshiftQueryParams, c.authWithPathCredentials(), c.xtreamStreamTimeshift)

	utils.InfoLog("[stream-share] Routes initialized with direct stream URL support")
}

// timeshiftQueryParams adapts query-style catchup to the path-style timeshift
// handler chain: it maps the query onto the path params (id = stream).
func (c *Config) timeshiftQueryParams(ctx *gin.Context) {
	q := ctx.Request.URL.Query()
	for _, k := range []string{"username", "password", "stream", "start", "duration"} {
		if q.Get(k) == "" {
			ctx.AbortWithStatus(http.StatusBadRequest)
			return
		}
	}
	id := q.Get("stream")
	if path.Ext(id) == "" { // path-style ids carry the extension (e.g. 42.ts)
		id += ".ts"
	}
	ctx.Params = gin.Params{{Key: "username", Value: q.Get("username")}, {Key: "password", Value: q.Get("password")},
		{Key: "duration", Value: q.Get("duration")}, {Key: "start", Value: q.Get("start")}, {Key: "id", Value: id}}
}
