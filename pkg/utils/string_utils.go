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

package utils

import (
	"fmt"
	"net/url"
	"strings"
	"time"
)

// MaskString masks sensitive parts of strings for logging.
func MaskString(s string) string {
	switch {
	case len(s) == 0:
		return "[empty]"
	case len(s) <= 8:
		return s[:1] + "******"
	default:
		return s[:4] + "..." + s[len(s)-4:]
	}
}

// MaskURL masks sensitive parts of URLs for logging: user/pass path segments
// of stream URLs, query credentials (via MaskQuery) and userinfo.
func MaskURL(urlStr string) string {
	query := ""
	if i := strings.IndexByte(urlStr, '?'); i >= 0 {
		urlStr, query = urlStr[:i], urlStr[i+1:]
	}
	parts := strings.Split(urlStr, "/")
	// Stream URLs carry the username and password as the two path segments
	// just before the stream id; mask them at the classic fixed positions and
	// counted from the end so base-path prefixes cannot shift them out of the
	// mask (over-masking is safe; leaking is not).
	mask := map[int]bool{}
	if len(parts) >= 7 {
		mask[4], mask[5] = true, true
	}
	if len(parts) >= 6 {
		mask[len(parts)-3], mask[len(parts)-2] = true, true
	}
	for i := range mask {
		parts[i] = MaskString(parts[i])
	}
	if len(parts) >= 3 && strings.HasSuffix(parts[0], ":") {
		if at := strings.LastIndex(parts[2], "@"); at >= 0 {
			parts[2] = "***@" + parts[2][at+1:] // userinfo has no logging value
		}
	}
	out := strings.Join(parts, "/")
	if query == "" {
		return out
	}
	return out + "?" + MaskQuery(query)
}

// MaskQuery masks the username/password parameters of a raw query string.
// Keys are decoded once (as net/url decodes them for authentication) before
// comparing, so encoded spellings cannot bypass the mask; undecodable keys
// fail closed.
func MaskQuery(rawQuery string) string {
	parts := strings.Split(rawQuery, "&")
	for i, kv := range parts {
		k, _, _ := strings.Cut(kv, "=")
		d, err := url.QueryUnescape(k)
		switch {
		case err != nil:
			parts[i] = "***"
		case d == "username" || d == "password":
			parts[i] = k + "=***"
		}
	}
	return strings.Join(parts, "&")
}

// HumanDuration formats a duration into a short, human-friendly string (e.g., "2 minutes", "3 hours").
func HumanDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d seconds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d minutes", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	}
}

// HumanBytes formats a byte count into a short, human-friendly string (e.g., 1.2 GB)
func HumanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	pre := []string{"KB", "MB", "GB", "TB", "PB", "EB"}
	if exp >= len(pre) {
		exp = len(pre) - 1
	}
	return fmt.Sprintf("%.1f %s", float64(b)/float64(div), pre[exp])
}
