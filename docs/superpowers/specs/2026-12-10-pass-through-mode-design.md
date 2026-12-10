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

- Changing normal mode's stream handling (sharing, switch rule, failover,
  catchup, slates): untouched.
- Reporting more than 1 connection in normal mode, also with fallbacks
  configured. Fallbacks add capacity across *users*, but one login is still
  limited to one channel by the switch rule, so a player told "2" (multiview,
  a chained instance) would have its first channel cut. Decided: normal mode
  stays at 1.
- Connection counting or queueing in pass-through mode: the provider
  enforces its own limit.

## Anti-goals

- Leaking provider-identifying data to players: the provider's address,
  ports, real username or password must never appear in the login answer.
- Any behaviour change in normal mode beyond the login fields below.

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

Values come from the cached account info the provider-info refresher keeps
(`provider-info-refresh-minutes`, default 15). Builder's call (proposed):
while that cache is empty (provider never answered yet), use today's
stand-in values for the passed-on fields, so a login never fails because the
provider is slow. Keep the wire format of today's answer: strings for
numbers and timestamps (Unix seconds), as players expect Xtream panels to
send them.

## Pass-through mode

### Switch

New setting `PASS_THROUGH` / `--pass-through` (bool, default off).

### What it does

**Media requests** — live (`/live/...`, bare `/:user/:pass/:id`), movie,
series, timeshift (path and `timeshift.php` forms) and the `/play/` token
route — skip the session manager entirely: each client request opens its own
provider request and the response is copied straight back, status and
headers included. The existing raw path `Config.stream`
(`pkg/server/proxy_handlers.go`) already does this and is the one to reuse.
No sharing between clients on the same channel, no switch rule, no slot
arbitration, no failover, no slates, no local catchup.

HLS: playlists must still be rewritten so segment URLs point at StreamShare
instead of the provider (the existing HLS handlers do this); segment
requests are then proxied raw. Builder to confirm the current HLS path holds
no session-manager state that would need bypassing too.

**Features forced off at startup** (logged once, overriding their own
settings): local catchup, error slates, VOD cache, failover to other
instances (`failover-instances`; the instance also stops serving as a
fallback for others), stream tech probe, Discord bot, provider slot
arbitration (`provider-max-connections` treated as `-1`).

**Kept**: user accounts and login (basic auth / LDAP), channel, VOD and
series lists, EPG, logos/asset proxy, catalogue filter, the internal API,
the provider-info refresher (needed for the login answer).

Owner's decision: raw proxy, not "share but drop the switch rule" — it
should stay true to the pass-through idea, even though a second viewer on
the same channel uses a second provider connection.

### Dashboard and history (builder's call, proposed)

Pass-through streams do not go through the session manager, so they do not
appear in `/api/internal/streams`, viewer lists or watch history. Proposed:
accept that for the first version and show "pass-through" in
`/api/internal/instance` (and the Suite), so an empty viewer list is not
mistaken for a fault.

## Suite

New instance field in `server/src/schema/instance.js`:
`passThrough` → env `PASS_THROUGH`, checkbox, label "Pass-through (plain
proxy)", help text listing what it turns off and that players then see the
provider's real connection limit. Group: next to failover.

Builder's call (proposed): when on, the Suite shows the overridden fields
(catchup, slates, VOD cache, fallbacks, tech probe, Discord) as disabled
with a note, rather than hiding them, so their values survive turning the
switch off again. The Suite also refuses to list a pass-through instance as
someone else's fallback.

Separate PR in the Suite repo, after the stream-share change ships in an
image.

## Approaches considered

1. **Separate raw path (chosen).** With the switch on, media handlers call
   the existing raw proxy instead of the session manager; features are
   forced off at startup. Small, easy to review, normal mode untouched.
2. **Flags inside the session manager** ("no sharing", "no switch rule").
   Reuses code but adds branches to the most delicate part of StreamShare
   and risks normal-mode regressions. Rejected for that reason.
3. **Report 1 + number of fallbacks in normal mode.** Rejected: one login is
   still limited to one channel, so the number would be wrong for exactly
   the clients that use it.

## Testing

- Unit: login answer in both modes, with and without cached account info
  (field values and string formats).
- Unit: with the switch on, a media request reaches the provider without the
  session manager (two concurrent requests for different channels → two
  provider requests, neither cut; two for the same channel → two provider
  requests).
- Live check on the dev suite: an instance in pass-through mode in front of
  a two-connection account; a second instance chained behind it with
  `PROVIDER_MAX_CONNECTIONS` unset should now pick up `max_connections: 2`
  and hold two channels at once.
