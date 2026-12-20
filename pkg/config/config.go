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

package config

import (
	"net/url"

	"github.com/lucasduport/stream-share/pkg/filter"
)

// Set a Cache Folder to save responses into
var CacheFolder string

// CredentialString represents an stream-share credential.
type CredentialString string

// PathEscape escapes the credential for an url path.
func (c CredentialString) PathEscape() string {
	return url.PathEscape(string(c))
}

// String returns the credential string.
func (c CredentialString) String() string {
	return string(c)
}

// HostConfiguration containt host infos
type HostConfiguration struct {
	Hostname string
	Port     int
}

// ProxyConfig Contain original m3u playlist and HostConfiguration
type ProxyConfig struct {
	// CatalogStorage is where cached provider catalogues are kept: memory or disk.
	CatalogStorage       string
	HostConfig           *HostConfiguration
	XtreamUser           CredentialString
	XtreamPassword       CredentialString
	XtreamBaseURL        string
	XtreamGenerateApiGet bool
	M3UCacheExpiration   int
	M3UFileName          string
	// M3UDedupEnabled removes redundant tracks (same Xtream stream ID listed
	// twice, or same-title copies differing only by language/quality) from
	// the generated M3U, keeping the best source per duplicate group.
	M3UDedupEnabled bool
	// M3UDedupPreferredLangs is a comma-separated, ordered list of preferred
	// audio language codes (e.g. "fra,eng"); among equal-quality duplicates
	// the entry in the most preferred language wins.
	M3UDedupPreferredLangs string
	// SeriesEpisodeDedupEnabled merges the duplicate copies of an episode that
	// some providers list several times in get_series_info (same season,
	// number, title and technical fingerprint), keeping one.
	SeriesEpisodeDedupEnabled bool
	// SeriesEpisodeDedupTagVariants appends a technical tag (e.g. "HEVC
	// 10-bit") to the titles of an episode's kept alternative encodes.
	SeriesEpisodeDedupTagVariants bool
	CustomEndpoint                string
	CustomId                      string
	RemoteURL                     *url.URL
	AdvertisedPort                int
	HTTPS                         bool
	User, Password                CredentialString

	// CatalogFilter keeps only the catalogue entries (live channels, movies,
	// series) that pass its regular expressions, in every list served to
	// players: player_api, get.php and xmltv.php. Empty filters nothing.
	CatalogFilter filter.Config

	// LDAP authentication fields
	LDAPEnabled        bool
	LDAPServer         string
	LDAPBaseDN         string
	LDAPBindDN         string
	LDAPBindPassword   string
	LDAPUserAttribute  string
	LDAPGroupAttribute string
	LDAPRequiredGroup  string
	// LDAPAuthCacheMinutes caches successful LDAP authentications for this long.
	// 0 disables the cache, so every request re-checks the directory.
	LDAPAuthCacheMinutes int

	// Reverse proxy / public URL configuration
	ReverseProxyEnabled bool
	PublicBaseURL       string

	// FailoverKey is the key other StreamShare instances present to borrow a
	// provider connection for a live channel; empty = this instance never lends.
	FailoverKey string

	// FailoverInstances is the ordered JSON list of instances to try when a live
	// channel cannot start here: [{"name":"...","url":"http://...","key":"..."}].
	FailoverInstances string
	// CorsAllowedOrigins allowlists exact browser origins for cross-origin
	// (CORS) requests (CORS_ALLOWED_ORIGINS, comma-separated). Empty — the
	// default — denies all cross-origin browser access; requests without an
	// Origin header (IPTV players) are unaffected.
	CorsAllowedOrigins string

	// VOD caching configuration
	VODCacheEnabled    bool
	VODCacheStaleHours int
	VODExtOrder        string
	VODExtProbeEnabled bool

	// Catchup configuration
	CatchupEnabled           bool
	CatchupDurationHours     int
	CatchupPauseGraceMinutes int
	// CatchupProviderTimezone is the IANA zone the provider expects catchup
	// start times in; empty derives it from the provider's login response.
	CatchupProviderTimezone string

	// Error slate configuration: on upstream failure, show the reason on screen
	// instead of dropping the stream. Requires ffmpeg in the image.
	ErrorSlateEnabled         bool
	ErrorSlateRetryMaxMinutes int
	ErrorSlateMessagesFile    string
	// SlateCacheStaleHours prunes rendered slate clips not modified within this
	// many hours (they are regenerated on demand). 0 uses the built-in default;
	// a negative value disables pruning.
	SlateCacheStaleHours int

	// RadioCardEnabled renders a station card (logo + name) as video on
	// audio-only radio streams. Requires ffmpeg in the image.
	RadioCardEnabled bool

	// RadioCardPreferRadioBrowser looks station logos up in Radio Browser
	// before the provider's own icon. Only matters when RadioCardEnabled is on.
	RadioCardPreferRadioBrowser bool

	// Session / stream timeout configuration
	SessionTimeoutMinutes        int
	StreamTimeoutMinutes         int
	TempLinkHours                int
	MultiplexStallTimeoutSeconds int

	// Internal API / Discord configuration
	InternalAPIKey     string
	DiscordBotToken    string
	DiscordAdminRoleID string
	DiscordAPIURL      string

	// Dashboard configuration
	// InstanceName identifies this deployment when its API data is combined with
	// other stream-share instances in an external dashboard. Defaults to the
	// machine hostname when unset.
	InstanceName string

	// ProviderInfoRefreshMinutes is how often the upstream provider's own
	// subscription state (expiry, connection limit, active connections) is
	// re-read from its player_api.php login response for the dashboard API.
	// Those facts change on the order of days, so the default (15 minutes) is
	// already generous; raise it to make provider traffic even rarer.
	ProviderInfoRefreshMinutes int

	// ProviderMaxConnections caps the media connections stream-share opens to
	// the provider at once (live streams, VOD cache downloads, direct VOD
	// proxying). When full, what someone is watching preempts downloads nobody
	// watches any more, which pause and resume later. 0 (default) uses the
	// limit the provider reports (max_connections) and no limit while it is
	// unknown; a positive value forces a limit; -1 disables arbitration.
	ProviderMaxConnections int

	// PassThrough turns stream-share into a raw proxy: every client connection
	// gets its own provider connection and the shared-stream features are off
	// (see ApplyPassThrough).
	PassThrough bool

	// StreamTechProbeEnabled turns on best-effort audio/video technical info
	// (codec, resolution, bitrate, ...) for active live streams, exposed via the
	// dashboard API. It samples bytes already flowing through the existing
	// shared upstream connection (no extra connection to the provider) and
	// analyzes them with ffprobe, which must be present in the runtime image.
	StreamTechProbeEnabled bool

	// Provider health check. When enabled, stream-share periodically probes one
	// configured live channel and reports whether the IPTV provider is serving us
	// or blocking our current egress IP (HTTP 456 — typical when the VPN server's
	// IP has been banned). It surfaces this via /healthz (driving the Docker
	// HEALTHCHECK) and an authenticated force-probe at /api/internal/health.
	//
	// stream-share only *reports* health. Reconnecting the VPN on a bad result is
	// intentionally left to an external service so this app carries no dependency
	// on gluetun or any particular VPN. See docker-compose.yml for a worked
	// example of such a watchdog.
	HealthCheckEnabled bool
	// HealthCheckStreamID is the live channel id to probe (as it appears in a
	// stream URL, e.g. "12345" or "12345.ts").
	HealthCheckStreamID string
	// HealthCheckBlockedCodes is a comma-separated list of upstream HTTP status
	// codes that mean "our egress IP is blocked" (reported as "blocked" rather
	// than a generic "error"). Defaults to "456", which many Xtream providers
	// use — but that code is outside the HTTP standard, so providers may use
	// others; hence it is configurable rather than hardcoded.
	HealthCheckBlockedCodes string
	// HealthCheckTimes is an optional comma-separated list of local wall-clock
	// times (HH:MM, in the container's TZ) at which to self-probe, e.g.
	// "04:00,16:00". When empty, probes only happen at startup and on demand via
	// the force-probe endpoint, leaving all scheduling to the external watchdog.
	HealthCheckTimes string
	// HealthCheckTimeoutSeconds bounds a single probe. Defaults to 15 when unset.
	HealthCheckTimeoutSeconds int
	// HealthCheckMinIntervalSeconds is the minimum spacing between real provider
	// probes, so the force-probe endpoint cannot be used to hammer the provider
	// (which is exactly what gets an IP blocked). Defaults to 60 when unset.
	HealthCheckMinIntervalSeconds int
	// HealthCheckStaleMinutes, when > 0, makes /healthz report unhealthy if the
	// last probe is older than this — catching a probing loop that has silently
	// stalled. Disabled (0) by default.
	HealthCheckStaleMinutes int
}

// ApplyPassThrough switches off every feature that pass-through mode replaces.
// It does nothing when PassThrough is false.
func (c *ProxyConfig) ApplyPassThrough() {
	if !c.PassThrough {
		return
	}
	c.CatchupEnabled = false
	c.ErrorSlateEnabled = false
	c.RadioCardEnabled = false
	c.RadioCardPreferRadioBrowser = false
	c.VODCacheEnabled = false
	c.FailoverInstances = ""
	c.FailoverKey = ""
	c.StreamTechProbeEnabled = false
	c.DiscordBotToken = ""
	c.ProviderMaxConnections = -1
}
