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
	"net/http"
	"net/url"

	"github.com/gin-gonic/gin"
	"github.com/lucasduport/stream-share/pkg/utils"
)

// passThroughStream proxies one player request to the provider on its own
// upstream connection: no sharing, no session bookkeeping.
func (c *Config) passThroughStream(ctx *gin.Context, oriURL *url.URL) {
	resp, err := c.openUpstream(ctx, oriURL)
	if err != nil {
		utils.ErrorLog("Pass-through: upstream %s failed: %v", utils.MaskURL(oriURL.String()), err)
		ctx.AbortWithStatus(http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	c.writeProxied(ctx, resp, oriURL, isVODPath(oriURL.Path))
}
