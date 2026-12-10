# Pass-through mode and real account info — design

Date: 2026-12-10
Status: draft for review

## Why

Two problems showed up while testing a provider account that allows two
connections, with one StreamShare instance chained behind another:

1. **The login answer is made up.** StreamShare answers every player's
   `player_api.php` login with a fixed `user_info` block: `max_connections`
   is always `1`, `exp_date` is "now + 1 year", `status` is always `Active`,
   and so on (`pkg/server/xtream_handlers_api.go`). Players never see the
   real expiry date or account status, even though StreamShare already
   fetches them from the provider every 15 minutes
   (`pkg/xtream/account.go`, `pkg/server/handlers_provider.go`).
2. **A chained instance can never use more than one upstream connection.**
   The upstream instance sees one login, and its switch rule (one channel per
   login; a new channel stops the previous one) cuts the first stream as soon
   as the second starts. The owner wants an instance that can act as a plain
   proxy, so another instance (or any client) behind it gets every
   connection the provider account allows.

## Goals

- Pass selected provider account fields on to players in the login answer.
- A per-instance **pass-through switch** that turns StreamShare into a raw
  proxy for media: every client connection gets its own provider
  connection, with none of StreamShare's stream features in between.
- With pass-through on, report the provider's real `max_connections`.
- A Suite field to turn the switch on per instance.

## Non-goals

- Any change to normal mode beyond the login fields below: sharing, the
  switch rule, failover, catchup and slates stay as they are.
- Reporting more than 1 connection in normal mode, also with fallbacks
  configured (see Approaches, option 3).
- Connection counting or queueing in pass-through mode: the provider
  enforces its own limit.
- Showing pass-through streams in the dashboard's viewer list or watch
  history (see below).

## Anti-goal

Leaking provider-identifying data to players: the provider's address,
ports, real username or password must never appear in the login answer or
in media responses. For media this holds already: `streamHTTPClient`
(`pkg/server/proxy_handlers.go`) follows provider redirects server-side, so
no `Location` header reaches the player, and HLS playlists are rewritten.
Pass-through adds a test for both (a provider 302 and an absolute segment
URL) rather than new code.

## Login answer (`user_info`), both modes

Decided by the owner, field by field:

| Field | Value |
|---|---|
| `username`, `password` | the StreamShare user's own login (unchanged) |
| `status` | provider's value |
| `auth` | always `"1"` |
| `message` | fixed: `This connection is offered to you by StreamShare.` |
| `exp_date` | provider's value |
| `is_trial` | provider's value |
| `created_at` | provider's value |
| `max_connections` | pass-through on: provider's value; off: always `"1"` |
| `active_cons` | always `"0"` |
| `allowed_output_formats` | fixed: `["m3u8","ts"]` |

`server_info` stays exactly as today (StreamShare's own address, ports,
`UTC`, its own clock).

Source: the parsed `AccountInfo` from `providerAccountCached()`
(`pkg/server/handlers_provider.go`). It never contacts the provider, so a
login never waits on it. Do not use `providerAccount(false)`, which fetches
when the cache is stale. No second cache or fetcher.

Wire format stays as today: strings for numbers, Unix seconds for dates.

Builder's calls (proposed):
- Cache empty (first fetch not done yet; the refresher waits ~10 s after
  startup): use today's stand-in values for every passed-on field.
- `ExpiresAt` nil means the provider reports no expiry: send `exp_date` as
  `null`, as Xtream panels do for unlimited accounts.
- `MaxConnections` 0 means "not reported": send `"1"`.

## Pass-through mode

### Switch

New setting `PASS_THROUGH` / `--pass-through` (bool, default off): one
field in `pkg/config/config.go`, bound like the existing ones.

### One override point at config load

When the switch is on, `cmd/root.go` overrides the config once, where it is
built, and logs one line naming what it turned off:
`CatchupEnabled`, `ErrorSlateEnabled`, `VODCacheEnabled`,
`FailoverInstances` and `FailoverKey` (cleared, so the instance also rejects
fallback requests from others), `StreamTechProbeEnabled`,
`DiscordBotToken`, and `ProviderMaxConnections = -1` (the existing "no
arbitration" value in `pkg/server/provider_slots.go`). Subsystems then see
"disabled" and are never started; no runtime pass-through checks inside
them.

The provider-info refresher must stay on: the login answer needs it.

### One switch point for media

`xtreamStream` (`pkg/server/xtream_handlers_stream.go`) gets the only
branch: with pass-through on it calls the existing raw proxy `Config.stream`
(`pkg/server/proxy_handlers.go`) instead of the session manager. That covers
live, the bare `/:user/:pass/:id` route and `/play/`. Timeshift and movie /
series requests already fall through to raw proxying once catchup and the
VOD cache are off. No per-handler checks.

Result: each client request opens its own provider request, and the
response is copied straight back with its status and headers. There is no
sharing between clients on the same channel, no switch rule, no slots,
failover, slates or local catchup.

HLS: playlists keep being rewritten by the existing `m3u8ReverseProxy` /
`rewriteM3U8` (`pkg/server/proxy_handlers.go`, `image_proxy.go`), so
segment URLs point at StreamShare. Two points for the builder:
- Confirm the HLS handlers (`xtreamHlsStream`, `xtreamHlsrStream`) hold no
  session-manager state that the single switch point would miss.
- `m3u8ReverseProxy` reads every response fully into memory before checking
  for `#EXTM3U`, segments included. Each pass-through viewer has their own
  connection, so this multiplies. Check the content type or the first bytes,
  rewrite only playlists, and stream everything else through
  `writeUpstreamResponse`.

**Kept**: user accounts and login (basic auth / LDAP), channel, VOD and
series lists, EPG, logos/asset proxy, catalogue filter, the internal API,
the provider-info refresher.

### Dashboard

Pass-through streams skip the session manager, so they do not appear in
`/api/internal/streams`, viewer lists or watch history. The Suite already
knows the instance is in pass-through from its own config and labels it,
so an empty viewer list is not mistaken for a fault. No new API field.

## Suite

New instance field in `server/src/schema/instance.js`:
`passThrough` → env `PASS_THROUGH`, checkbox, label "Pass-through (plain
proxy)". Its help text lists what it turns off and says players then see
the provider's real connection limit. Group: next to failover. The other
fields stay as they are, so their values survive turning the switch off.

Builder's call (proposed): the fallback picker leaves out pass-through
instances, as a hint only. The guarantee is server-side (cleared
`FailoverKey`).

Separate PR in the Suite repo, after the stream-share change ships in an
image.

## Approaches considered

1. **Separate raw path (chosen by the owner).** With the switch on,
   `xtreamStream` calls the existing raw proxy instead of the session
   manager, and features are overridden once at config load. The owner
   wanted a true raw proxy, not "share but drop the switch rule", even
   though a second viewer on the same channel uses a second provider
   connection. Small, easy to review, normal mode untouched.
2. **Flags inside the session manager** ("no sharing", "no switch rule").
   Reuses code but adds branches to the most delicate part of StreamShare
   and risks normal-mode regressions. Rejected for that reason.
3. **Report 1 + number of fallbacks in normal mode.** Rejected by the owner.
   Fallbacks add capacity across *users*, but one login is still limited to
   one channel by the switch rule. A player told "2" (multiview, a chained
   instance) would have its first channel cut.

## Testing

- Unit: login answer in both modes, with and without cached account info
  (field values, string formats, nil expiry, unreported limit).
- Unit: with the switch on, a media request reaches the provider without the
  session manager. Two concurrent requests for different channels give two
  provider requests, neither cut. Two for the same channel also give two
  provider requests.
- Unit: config override turns off every listed feature and clears the
  failover key.
- Live check on the dev suite: an upstream instance in pass-through mode in
  front of a two-connection account; a second instance chained behind it
  with `PROVIDER_MAX_CONNECTIONS` unset picks up `max_connections: 2` and
  holds two channels at once.
