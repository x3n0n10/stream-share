# Radio station card — design

Date: 2026-12-19
Status: draft, awaiting owner approval

## Intent

Radio channels on Xtream providers are MPEG-TS streams with an audio track and
no video track (sampled: a single MP3 track, 128 kbit/s, 48 kHz). StreamShare
passes them through untouched. Players without a radio mode — TiviMate is the
one that prompted this — show a black screen while the audio plays.

The owner wants that black screen replaced with a still "station card": the
station's logo with its name underneath. It is cosmetic: it must never cost
the audio.

Background: Xtream `get_live_streams` marks radio with
`stream_type: "radio_streams"` (TV is `live`, on some providers also
`created_live`). Some providers list radio as plain `live` channels, and M3U
clients get no type at all.

## Goals

- When enabled, every viewer of a radio stream on the live MPEG-TS path gets a
  video track showing a static card next to the unchanged audio.
- Card picture, first match wins:
  1. the provider's own `stream_icon` for that channel;
  2. a logo found by station name in Radio Browser (radio-browser.info);
  3. a built-in generic radio icon.
  The station name is always drawn below the picture.
- Off by default, switchable per instance, from the Suite.

## Non-goals

- Logos found by lookup do **not** go into the channel list / playlist /
  `stream_icon` StreamShare hands out (owner's decision: on screen only). So no
  ahead-of-time lookups for all stations.
- No "now playing" song info (the streams carry none).
- No moving content (clock, elapsed time) on the card.
- No change for VOD, catchup, TV channels, or radio requested through the HLS
  route.

## Anti-goals (a failure even if it "works")

- Audio drops, stutters, or a stream fails to start because of the card (see
  Failure handling).
- The wrong station's logo on screen. A weak name match counts as a miss.
- Timestamp jumps in the output that TiviMate stalls on.
- A slower channel start because of the card or the logo lookup.

## Constraints

- ffmpeg is already in the image and used by `pkg/slate` for error slates
  (1280×720, dark background, `drawtext`). The card uses the same look and
  font.
- Pass-through mode turns off error slates and other processing; the radio
  card is off in pass-through mode too, regardless of the setting.
- One upstream connection per channel is shared by all viewers
  (`streamToClients` → `fanOut`). The card works on that shared stream, so one
  ffmpeg serves all viewers of a station. It adds no upstream connections.
- Radio Browser is a free public API: send a generic, descriptive User-Agent
  (no personal contact details) and look each station up at most once.
- Nothing pushed to GitHub may contain the owner's provider names, channel
  names or URLs; tests use made-up station names.

## Approaches considered

**A. One ffmpeg per active radio station, adding video live (picked by the
owner).** The shared upstream stream is piped into ffmpeg; ffmpeg copies the
audio (`-c:a copy`) and adds a video track from the card at ~1 fps, output
MPEG-TS, which is fanned out to viewers. ffmpeg keeps audio and video in sync.
Cost: one extra process per station while someone listens, and a fallback path
when it dies. CPU is low (one still image, low frame rate).

**B. Pre-render a short card clip once, splice it into the stream in Go.** No
long-running process, but StreamShare would have to rewrite the clip's
timestamps continuously to follow the live audio — fragile code in exactly the
area (TS clocks) TiviMate is sensitive to, to save little CPU. Rejected.

**C. Let the player show a picture.** TiviMate can't be told to over
Xtream/M3U. Rejected.

## Design

### Where it sits

A generic stream-transform step in `pkg/session`: an optional wrapper around
the upstream reader, created once per buffer (per shared stream) and living as
long as the buffer, between the upstream and the buffer/fan-out. The radio card
is its only implementation for now. `fanOut` and the client code stay unaware
of it. The pause/timeshift buffer stores the transformed output, so pausing and
rewinding keep showing the card.

### Which streams get a card

One `isRadio` decision per buffer:

- `stream_type == "radio_streams"` in the catalog → radio, straight away.
- Otherwise, inside the transform step, the PMT in the first bytes of the
  stream decides: audio and no video → radio. This parses bytes already read
  for fan-out (no ffprobe, no extra connection). The start is held back at
  most about 1.5 s while waiting for a PMT; none by then → treated as TV and
  passed through.

Eligibility and the on/off check follow the existing `slateEligible` /
`slateEnabled` pattern in `pkg/session/slate_fallback.go`.

### Setting

- New instance flag/env `--radio-card-enabled` / `RADIO_CARD_ENABLED`, default
  `false`, wired like the error slate (`cmd/root.go`, `pkg/config`,
  `setupErrorSlate` in `pkg/server/server.go`). The pass-through override is
  applied once in `pkg/config`, as for error slates.
- The logo lookup is part of the same setting (it sends station names to Radio
  Browser); no separate toggle.
- The Suite gets an on/off toggle per instance that sets the env, next to the
  existing error-slate options (`server/src/reconcile/instance.js` in the Suite
  repo).

### Card picture

- ffmpeg gets two inputs: the upstream audio (copied untouched) and a picture
  stream that StreamShare writes into it (e.g. `image2pipe` at ~1 fps). Every
  video frame is a keyframe, so a picture change shows within about a second
  plus the player's buffer.
- Cards are rendered once per (station, picture) with a short ffmpeg run in the
  slate look and kept on disk; StreamShare repeats the bytes of the current
  card. Reuse the slate helpers: font, text sanitising and truncation
  (`fontFile`, `sanitize`, `truncateRunes`); render dedupe (`lockKey`, content
  key via `hashView`, widened to cover the picture rather than adding a radio
  branch); the cache and pruning; and `Available()` for the ffmpeg check.
  Export or move them as needed.
- The picture switches live, without restarting the stream: start with the
  provider's `stream_icon` card if there is one, otherwise the generic radio
  icon card; when the lookup finds a logo, switch to the logo card (owner's
  choice: no restart needed).
- Layout: logo centred in the upper part, scaled to fit, station name below.
  Against burn-in (owner's request), logo and name swap places every 5
  minutes: a second card version per picture, switched like the logo switch.
  The generic icon is drawn with drawtext in the slate font (no image asset).
- Station name comes from the catalog; provider prefixes like `NL|` / `NL `
  are stripped for display and lookup.

### Logo lookup

- Own small package (e.g. `pkg/radiologo`): name cleanup, Radio Browser query,
  match check, logo download, cache.
- Name cleanup: symbols become spaces, except punctuation inside a word, `&` and
  `%`. A country code is taken off the front (2-4 letters before `|`, `:`, a
  closing bracket or a spaced ` - `, or exactly 2 upper-case letters before a
  space) and off the end (the same code again, or a known one), so
  `[NL] EXAMPLE RADIO NL` becomes `EXAMPLE RADIO`. Only a 2-letter code is used
  as country hint (`UK` becomes `GB`). Names starting with `#` are category
  headers and are never looked up.
- Radio Browser only searches for literal text. With a country hint the
  country's whole station list is fetched (kept in memory for a day) and matched
  here; without a hint, or without a match, a worldwide search is used.
- Match, best first: the same name ignoring case, accents, punctuation and
  spaces; the same name also ignoring `radio`/`fm` (at least 3 characters left);
  a station starting with the full name plus a space. If nothing is found, drop
  the last word and try again down to 2 words; shortened names accept the same
  name only. Stations come ordered by votes and need a favicon; if a logo does
  not download, the next match is tried (up to 8). PNG, JPEG, GIF and WebP work,
  SVG does not.
- A miss is kept for 7 days, but only for the same cleaned name.
- Never waits on the start path: the lookup runs in the background; on a hit
  the running stream switches picture (see Card picture). Later plays start
  with the logo straight away.
- Results (hits and misses) in one small JSON map in the data dir, loaded once
  at start and written on change; logo files next to it. Misses may be retried
  after a long interval.
- Downloaded logos: size-capped, image type checked, decoded before use.

### Failure handling

- ffmpeg missing → feature unavailable, streams pass through as today.
- ffmpeg fails to start or exits mid-stream → the transform step switches that
  buffer to raw pass-through for the rest of the buffer's life, and marks the
  switch as a TS discontinuity the way reconnects are marked (the marker in
  `pkg/catchup/discontinuity.go` can move to a shared package). A short
  glitch at that moment is acceptable; a stall or dropped connection is not.
  When the station starts again later (new buffer), the card is tried again.

### Catalog

Nothing in `pkg/` reads `stream_type == "radio_streams"` today. The builder
checks whether the cached catalog keeps `stream_type` and `stream_icon` per
channel at stream time, and adds them if not.

### Delivery

Two PRs: the instance change in this repo; the Suite toggle in the Suite repo
after the instance flag exists.

## Left to the builder

- How the picture stream is timed against the live audio (wall clock vs
  pacing frames from StreamShare), so video neither drifts nor stalls audio.
- How the transform step coexists with reconnects, failover and slate retries.
  Requirement: one ffmpeg per buffer lifetime, and the output timeline stays
  continuous across an upstream reconnect, or is marked as a discontinuity.
- Exact ffmpeg arguments (frame rate, codec, mux rate): minimal CPU and bitrate
  while TiviMate still shows the picture reliably.
- Name-matching rules and thresholds.
- Radio Browser mirror selection (resolve once, reuse until it fails) and
  retry policy.
- Tests: detection, lookup order and caching, matching, fallback on ffmpeg
  failure (with a fake ffmpeg / fixture, like the slate tests).
