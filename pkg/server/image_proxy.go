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
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/lucasduport/stream-share/pkg/utils"
)

const (
	imageSigningKeyFile = "image-signing.key"
	imageSigningKeySize = 32
)

// loadImageSigningKey returns the key that seals /img links (see newImageSealer), creating
// and persisting it on first use so links already handed to players survive
// a restart. Never returns nil: when the key cannot be stored it stays in
// memory only.
func loadImageSigningKey(dir string) []byte {
	path := filepath.Join(dir, imageSigningKeyFile)
	existing, err := os.ReadFile(path)
	if err == nil && len(existing) == imageSigningKeySize {
		return existing
	}
	key := make([]byte, imageSigningKeySize)
	if _, readErr := rand.Read(key); readErr != nil {
		panic(readErr) // crypto/rand failing is unrecoverable
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		// unreadable but present: keep the file, use an in-memory key
		utils.WarnLog("Image links: cannot read the signing key in %s (%v); links change on the next restart", dir, err)
		return key
	}
	_ = os.MkdirAll(dir, 0o755)                              // the cache root may not exist yet; a failure surfaces below
	tmp, err := os.CreateTemp(dir, imageSigningKeyFile+".*") // CreateTemp makes it 0600
	if err == nil {
		_, err = tmp.Write(key)
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Rename(tmp.Name(), path)
		}
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}
	if err != nil {
		utils.WarnLog("Image links: cannot store the signing key in %s (%v); links change on the next restart", dir, err)
	}
	return key
}

// imageSealer holds what seals /img links, derived once from the persisted
// key so links survive a restart. The AEAD is safe for concurrent use.
type imageSealer struct {
	aead     cipher.AEAD
	nonceKey []byte
}

func newImageSealer(key []byte) *imageSealer {
	k := sha256.Sum256(append([]byte("stream-share /img seal v1:"), key...))
	block, err := aes.NewCipher(k[:])
	if err != nil {
		panic(err) // a 32-byte key cannot fail
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return &imageSealer{aead: aead, nonceKey: append([]byte("stream-share /img nonce v1:"), key...)}
}

// sealer returns the image sealer, refusing to run without one.
func (c *Config) sealer() *imageSealer {
	if c.imageSeal == nil {
		panic("image seal key not set") // never seal with a key anyone can compute
	}
	return c.imageSeal
}

// sealImageURL encrypts and authenticates raw, so /img only fetches URLs this
// server handed out (it is otherwise an open fetch-any-URL proxy) and no
// provider host or credentials are readable in the link.
func (c *Config) sealImageURL(raw string) string {
	sl := c.sealer()
	aead := sl.aead
	// Synthetic nonce (HMAC of raw under its own label): the same URL always
	// seals to the same link, so players' image caches keep working, and GCM
	// nonce reuse only ever happens for an identical plaintext.
	m := hmac.New(sha256.New, sl.nonceKey)
	m.Write([]byte(raw))
	nonce := m.Sum(nil)[:aead.NonceSize()]
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nonce, nonce, []byte(raw), nil))
}

// openImageURL reverses sealImageURL; false for anything this server did not seal.
func (c *Config) openImageURL(sealed string) (string, bool) {
	b, err := base64.RawURLEncoding.DecodeString(sealed)
	aead := c.sealer().aead
	if err != nil || len(b) < aead.NonceSize() {
		return "", false
	}
	raw, err := aead.Open(nil, b[:aead.NonceSize()], b[aead.NonceSize():], nil)
	return string(raw), err == nil
}

// proxyImagePath returns the relative /img?url= path for raw, with no
// scheme or host — for callers with no live request (see marshallInto).
// Empty, malformed, or relative values are returned unchanged.
func (c *Config) proxyImagePath(raw string) string {
	if _, err := url.ParseRequestURI(raw); err != nil {
		return raw
	}
	customEnd := strings.Trim(c.CustomEndpoint, "/")
	if customEnd != "" {
		customEnd = "/" + customEnd
	}
	return customEnd + "/img?url=" + c.sealImageURL(raw)
}

// proxyImageURL rewrites an absolute image/asset URL to point at this
// proxy's generic asset route instead of the upstream provider, so
// clients never resolve icons/covers/manifests directly against the
// provider.
func (c *Config) proxyImageURL(ctx *gin.Context, raw string) string {
	path := c.proxyImagePath(raw)
	if path == raw {
		return raw // proxyImagePath left it untouched (empty/malformed/relative)
	}
	return c.requestBaseURL(ctx) + path
}

// rewriteM3U8 rewrites every segment, key, and sub-playlist URI in an HLS
// manifest body to point through this proxy instead of the upstream
// provider. Each URI is resolved against base (the manifest's own fetch
// URL) before being handed to proxyImageURL, so a manifest-relative URI
// and an absolute one are handled identically.
func (c *Config) rewriteM3U8(ctx *gin.Context, base *url.URL, body []byte) []byte {
	lines := strings.Split(string(body), "\n")
	for i, line := range lines {
		trimmed := strings.TrimRight(line, "\r")
		switch {
		case trimmed == "" || strings.HasPrefix(trimmed, "#") && !strings.Contains(trimmed, "URI="):
			// comments/tags without a URI attribute pass through unchanged
		case strings.Contains(trimmed, "URI="):
			// #EXT-X-KEY / #EXT-X-MAP: rewrite the quoted URI= attribute in place
			lines[i] = rewriteQuotedURI(trimmed, "URI=", func(raw string) string {
				return c.proxyImageURL(ctx, resolveM3U8URI(base, raw))
			})
		default:
			// a bare line is itself a segment or sub-playlist URI
			lines[i] = c.proxyImageURL(ctx, resolveM3U8URI(base, trimmed))
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

// resolveM3U8URI resolves a manifest URI (relative or absolute) against
// base, the manifest's own fetch URL. Left as-is if raw fails to parse;
// proxyImageURL's own ParseRequestURI check will no-op it too.
func resolveM3U8URI(base *url.URL, raw string) string {
	ref, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return base.ResolveReference(ref).String()
}

// rewriteQuotedURI finds the first key="..." attribute in line (e.g.
// "URI=") and replaces its quoted value via rewrite, leaving the rest of
// the line untouched. Returns line unchanged if the attribute isn't found
// or its quote is unterminated.
func rewriteQuotedURI(line, key string, rewrite func(string) string) string {
	idx := strings.Index(line, key)
	if idx == -1 {
		return line
	}
	start := idx + len(key)
	if start >= len(line) || line[start] != '"' {
		return line
	}
	end := strings.IndexByte(line[start+1:], '"')
	if end == -1 {
		return line
	}
	end += start + 1
	value := line[start+1 : end]
	return line[:start+1] + rewrite(value) + line[end:]
}

// assetProxy fetches an http(s) URL this server sealed (see sealImageURL)
// and streams it back, so upstream image/manifest URLs never reach the client
// directly. Players fetch these links with no way to attach credentials, so
// the seal in the link is the only gate; anything unsealed is a 403.
//
// A response whose Content-Type or requested path indicates an HLS
// manifest is buffered and run through rewriteM3U8 instead of streamed
// raw, so nested sub-playlist/segment/key URIs get pointed back at this
// same route — recursively, since a rewritten sub-playlist is fetched
// through /img again and re-enters this same check.
func (c *Config) assetProxy(ctx *gin.Context) {
	raw, ok := c.openImageURL(ctx.Query("url"))
	if !ok {
		ctx.AbortWithStatus(http.StatusForbidden)
		return
	}
	target, err := url.Parse(raw)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") {
		ctx.AbortWithStatus(http.StatusBadRequest)
		return
	}

	req, err := c.buildUpstreamRequest(ctx, target)
	if err != nil {
		_ = ctx.AbortWithError(http.StatusInternalServerError, utils.PrintErrorAndReturn(err))
		return
	}
	resp, err := streamHTTPClient.Do(req)
	if err != nil {
		_ = ctx.AbortWithError(http.StatusInternalServerError, utils.PrintErrorAndReturn(err))
		return
	}
	defer func() { _ = resp.Body.Close() }()

	c.writeProxied(ctx, resp, target, false)
}

// writeProxied writes an upstream response to the client: an HLS manifest
// (by Content-Type or target path) is buffered and rewritten through
// rewriteM3U8; anything else is streamed as is.
func (c *Config) writeProxied(ctx *gin.Context, resp *http.Response, target *url.URL, isVOD bool) {
	contentType := resp.Header.Get("Content-Type")
	isManifest := strings.Contains(contentType, "mpegurl") || strings.HasSuffix(strings.ToLower(target.Path), ".m3u8")
	if !isManifest {
		writeUpstreamResponse(ctx, resp, isVOD)
		return
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		_ = ctx.AbortWithError(http.StatusInternalServerError, utils.PrintErrorAndReturn(err))
		return
	}
	base := target
	if resp.Request != nil && resp.Request.URL != nil {
		base = resp.Request.URL
	}
	body = c.rewriteM3U8(ctx, base, body)
	mergeHttpHeader(ctx.Writer.Header(), resp.Header)
	// The rewritten body is a different length than upstream's; overwrite
	// the Content-Length mergeHttpHeader just copied from upstream, or the
	// client gets a length that doesn't match the actual body.
	ctx.Writer.Header().Set("Content-Length", strconv.Itoa(len(body)))
	ctx.Data(resp.StatusCode, contentType, body)
}

// requestBaseURL returns the "scheme://host[:port]" a client should use to
// reach this server, with no trailing slash. Priority:
//  1. PublicBaseURL, if the operator set one explicitly.
//  2. X-Forwarded-Proto/X-Forwarded-Host, but only when ReverseProxyEnabled
//     is on — an unset flag means untrusted client-supplied headers are
//     ignored, since any direct client could otherwise spoof the host used
//     in URLs handed back to itself.
//  3. The live request's own Host header (already includes a non-default
//     port, e.g. under Docker port-mapping the client's Host header
//     already reflects whatever external port they connected through).
//
// Protocol in cases 2-3 falls back to c.HTTPS when no forwarded-proto
// header is present.
func (c *Config) requestBaseURL(ctx *gin.Context) string {
	if base := strings.TrimRight(strings.TrimSpace(c.PublicBaseURL), "/"); base != "" {
		return base
	}

	protocol := "http"
	if c.HTTPS {
		protocol = "https"
	}
	host := ctx.Request.Host

	if c.ReverseProxyEnabled {
		if fh := ctx.Request.Header.Get("X-Forwarded-Host"); fh != "" {
			host = fh
		}
		if fp := ctx.Request.Header.Get("X-Forwarded-Proto"); fp != "" {
			protocol = fp
		}
	}

	return fmt.Sprintf("%s://%s", protocol, host)
}

// rewritePlaylistHostsTo makes an M3U body client-ready: every URL in it ends
// up on the current request's base URL. marshallInto only emits relative
// values, so a track or tvg-logo starting with "/" is ours to prefix as is.
// The streamed get.php rewrite (m3u_stream_rewrite.go) leaves the provider's
// absolute URLs in place, so those are mapped here: a track keeps just its
// path under the custom endpoint; url-tvg / x-tvg-url (whose provider value
// carries the provider's credentials) become this server's own guide for the
// viewer's credentials, or go when there are none; any other http(s) URL in an
// attribute or directive goes through /img.
// It works line by line, so a large playlist is never held in memory;
// ReadString has no line-length limit.
func (c *Config) rewritePlaylistHostsTo(ctx *gin.Context, r io.Reader, w io.Writer) error {
	base := c.requestBaseURL(ctx)
	customEnd := strings.Trim(c.CustomEndpoint, "/")
	if customEnd != "" {
		customEnd = "/" + customEnd
	}
	var guide string
	if user := ctx.Request.FormValue("username"); user != "" && c.XtreamBaseURL != "" { // only Xtream mode serves /xmltv.php
		guide = base + customEnd + "/xmltv.php?" + url.Values{"username": {user}, "password": {ctx.Request.FormValue("password")}}.Encode()
	}
	// A provider URL goes to our own routes (catchup templates keep their
	// placeholders, credentials become the local ones); anything else via /img.
	proxied := func(raw string) string {
		raw = strings.TrimSpace(raw)
		if local, _, ok := c.localizeProviderURL(base, raw); ok {
			return local
		}
		return base + c.proxyImagePath(raw)
	}
	attr := func(key, value string) (string, bool) {
		switch {
		case key == "url-tvg" || key == "x-tvg-url":
			return guide, guide != ""
		case key == "tvg-logo" && strings.HasPrefix(value, "/"):
			return base + value, true
		case key == "tvg-logo" && isFetchableURL(value):
			// We have no route for a provider's images: /img, unless it carries credentials.
			raw := strings.TrimSpace(value)
			if local, creds, _ := c.localizeProviderURL(base, raw); creds {
				return local, true
			}
			return base + c.proxyImagePath(raw), true
		case isFetchableURL(value):
			return proxied(value), true
		}
		return value, true
	}
	br := bufio.NewReader(r)
	bw := bufio.NewWriter(w)
	for {
		line, readErr := br.ReadString('\n')
		hasNL := strings.HasSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\n")
		trimmed := strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(trimmed, "#EXTM3U") || strings.HasPrefix(trimmed, "#EXTINF"):
			line = rewriteM3UAttrs(trimmed, attr) + line[len(trimmed):]
		case strings.HasPrefix(trimmed, "#"):
			line = rewriteEmbeddedURLs(trimmed, proxied) + line[len(trimmed):]
		case strings.HasPrefix(trimmed, "/"):
			line = base + trimmed
		case isHTTPURL(trimmed):
			if u, err := url.Parse(trimmed); err == nil {
				line = base + customEnd + u.EscapedPath()
			}
		}
		if _, err := bw.WriteString(line); err != nil {
			return err
		}
		if hasNL {
			if err := bw.WriteByte('\n'); err != nil {
				return err
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				return readErr
			}
			return bw.Flush()
		}
	}
}

// streamPlaylist serves the M3U file at path rewritten for this request.
func (c *Config) streamPlaylist(ctx *gin.Context, path string) {
	f, err := os.Open(path)
	if err != nil {
		_ = ctx.AbortWithError(http.StatusInternalServerError, utils.PrintErrorAndReturn(err))
		return
	}
	defer func() { _ = f.Close() }()
	ctx.Header("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, c.M3UFileName))
	w := responseWriter(ctx, "application/octet-stream")
	if err := c.rewritePlaylistHostsTo(ctx, f, w); err != nil {
		utils.WarnLog("playlist stream aborted: %v", err) // headers are already sent
	}
	_ = w.Close()
}

// rewriteM3UAttrs passes every key="value" attribute of an #EXTM3U/#EXTINF
// line through fn, which returns the new value, or false to drop the attribute.
func rewriteM3UAttrs(line string, fn func(key, value string) (string, bool)) string {
	var b strings.Builder
	for {
		eq := strings.Index(line, `="`)
		if eq < 0 {
			break
		}
		end := strings.IndexByte(line[eq+2:], '"')
		if end < 0 {
			break
		}
		end += eq + 2
		k := strings.LastIndexAny(line[:eq], " \t") + 1
		if value, keep := fn(line[k:eq], line[eq+2:end]); keep {
			b.WriteString(line[:eq+2])
			b.WriteString(value)
			b.WriteByte('"')
		} else {
			b.WriteString(strings.TrimRight(line[:k], " \t"))
		}
		line = line[end+1:]
	}
	b.WriteString(line)
	return b.String()
}

// rewriteEmbeddedURLs replaces each http(s) URL in line (up to the next blank,
// quote or |) that isFetchableURL accepts with fn(url).
func rewriteEmbeddedURLs(line string, fn func(string) string) string {
	var b strings.Builder
	for {
		i := strings.Index(line, "http://")
		if j := strings.Index(line, "https://"); j >= 0 && (i < 0 || j < i) {
			i = j
		}
		if i < 0 {
			break
		}
		n := strings.IndexAny(line[i:], " \t\"'|") // a | starts Kodi's header suffix
		if n < 0 {
			n = len(line) - i
		}
		u := line[i : i+n]
		b.WriteString(line[:i])
		if isFetchableURL(u) {
			u = fn(u)
		}
		b.WriteString(u)
		line = line[i+n:]
	}
	b.WriteString(line)
	return b.String()
}

func isHTTPURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}
