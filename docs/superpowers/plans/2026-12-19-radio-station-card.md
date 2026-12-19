# Radio Station Card Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Give audio-only radio streams a video track showing a still station card (logo + name) that switches from a radio icon to the found logo live.

**Architecture:** A generic per-buffer stream transform hook in `pkg/session`; its radio implementation in a new `pkg/radiocard` pipes the shared upstream TS into one ffmpeg (audio copied, pictures fed by Go over a second pipe at 1 fps) and fans out ffmpeg's output. Cards are rendered once per (name, picture) by `pkg/slate`. Logos come from the provider's `stream_icon` or Radio Browser via a new `pkg/radiologo`, looked up in the background.

**Tech Stack:** Go (existing module, vendored deps — no new dependencies), ffmpeg (already in the image), Radio Browser JSON API. Suite: Node (separate repo, separate PR).

**Spec:** `docs/superpowers/specs/2026-12-19-radio-station-card-design.md`

## Global Constraints

- Flag `--radio-card-enabled` / env `RADIO_CARD_ENABLED`, default `false`; forced off by pass-through mode (`ApplyPassThrough`).
- No new Go dependencies (`vendor/` stays as is).
- ffmpeg proven settings (spike): input 0 = upstream TS on stdin; input 1 = `-f image2pipe -framerate 1` on a pipe (fd 3); `-map 1:v -map 0:a -c:a copy -c:v libx264 -preset veryfast -tune stillimage -pix_fmt yuv420p -g 1 -r 1 -f mpegts pipe:1`.
- Burn-in guard: logo and name swap places every 5 minutes.
- Cards: 1280×720 JPEG, background `0x101010`, slate font (`fontFile()`); logo scaled to fit 360×360 at top centre; name in white, size 56, wrapped with `wrap()` at most 2 lines of 32 runes, ellipsised.
- Generic icon: drawn with drawtext (`((•))`, colour `0x888888`, size 160), no image asset.
- Radio Browser: User-Agent `stream-share`; one lookup per station ever (misses retried after 7 days).
- Logo download: max 1 MiB, must decode as PNG/JPEG/GIF (`image.DecodeConfig` with stdlib decoders), max 4096×4096.
- Live-channel detection hold: at most 1.5 s.
- Never push the owner's provider/channel names, URLs or logins. Tests use made-up names ("Radio Example FM").

## Review Focus

1. Upstream reconnect mid-stream (TS timestamps jump): audio must keep playing; ffmpeg must not exit or stall. Test in Task 5 (`TestTransformSurvivesReconnect`) and in Task 7 with a stream that reconnects; Task 6 with a fixture that concatenates two TS segments with a PTS jump.
2. ffmpeg exits mid-stream: viewers keep audio with a discontinuity marker, no disconnect. Tests in Task 5 (`TestTransformGiveUpEmitsRawWithDiscontinuity`) and Task 6 (`TestRadioGivesUpOnExit`).
3. A slow client or slow Radio Browser must never stall the pump: picture writes and lookups are non-blocking. Test in Task 3 (lookup with a hanging server returns immediately) and Task 6 (`TestRadioWriteNeverBlocks`).
4. Hostile names (quotes, colons, `%`, very long, emoji) in drawtext. Test in Task 2.
5. Logo URL returning HTML, a huge file, or a redirect loop: falls back to the icon. Test in Task 3.

---

### Task 1: Setting

**Files:**
- Modify: `cmd/root.go` (flag next to `error-slate-enabled`), `pkg/config/config.go` (field `RadioCardEnabled bool`; set false in `ApplyPassThrough`)
- Test: `pkg/config/config_test.go`

**Interfaces:**
- Produces: `config.RadioCardEnabled bool`

- [ ] **Step 1:** Test `TestApplyPassThroughDisablesRadioCard`: config with `PassThrough: true, RadioCardEnabled: true` → after `ApplyPassThrough`, `RadioCardEnabled == false`.
- [ ] **Step 2:** Run `go test ./pkg/config -run RadioCard` → FAIL (unknown field).
- [ ] **Step 3:** Add the field, the flag (`"Show a station card (logo + name) as video on audio-only radio streams (requires ffmpeg)"`, default false), the viper read, and the pass-through reset.
- [ ] **Step 4:** Run the test → PASS; `go build ./...`.
- [ ] **Step 5:** Commit `feat(config): radio card flag`.

### Task 2: Card rendering in pkg/slate

**Files:**
- Create: `pkg/slate/card.go`
- Test: `pkg/slate/card_test.go`

**Interfaces:**
- Consumes: `fontFile`, `sanitize`, `wrap`, `lockKey`, `Available`, `g.dir` (same package).
- Produces:
  - `type Card struct { Name string; LogoPath string; Flipped bool }` (LogoPath "" = generic icon; Flipped = name on top, picture below, against burn-in)
  - `func (g *Generator) CardImage(c Card) (string, error)` — path of a cached JPEG, rendered once per content key.
  - `func cardFilter(name string, hasLogo, flipped bool) string` (unexported, testable without ffmpeg).

- [ ] **Step 1:** Tests:
  - `TestCardFilterWrapsLongName`: a 70-rune name → filter has exactly 2 name `drawtext` entries, second ends in `…`.
  - `TestCardFilterSanitizesName`: name `a'b:c%d\e` → no raw `'`, `:` or `%` from the name in the filter (same rules as `TestBuildFilter...` slate tests).
  - `TestCardFilterIconWithoutLogo` / `WithLogo`: icon drawtext present only when `hasLogo` false; `overlay` present only when true.
  - `TestCardFilterFlipped`: flipped → name y-positions above the picture's, not flipped → below.
  - `TestCardImageCachesByContent` (skip when ffmpeg missing, like existing slate tests): same Card twice → same path, one file; different LogoPath or Flipped → different path.
- [ ] **Step 2:** `go test ./pkg/slate -run Card` → FAIL.
- [ ] **Step 3:** Implement. Cache key: `hashView("card", name, logoPath, f)` with `f` = `"flipped"` or `""` (logo files are content-named); file `card-<key>.jpg`. Render as in the spike: `-f lavfi -i color=c=0x101010:s=1280x720 [-i logo] -frames:v 1 -filter_complex ...`. Partial file removed on failure (as `Clip`).
- [ ] **Step 4:** Tests PASS.
- [ ] **Step 5:** Commit `feat(slate): station card images`.

### Task 3: pkg/radiologo

**Files:**
- Create: `pkg/radiologo/name.go`, `pkg/radiologo/finder.go`
- Test: `pkg/radiologo/name_test.go`, `pkg/radiologo/finder_test.go`

**Interfaces:**
- Produces:
  - `func CleanName(name string) (clean, country string)` — strips provider prefixes (`XX|`, `XX:`, `XX -`, `XX ` when XX is a 2–3 letter upper-case code) and returns the code as country hint. **Superseded by the Task 3b rules (see the design doc, Logo lookup).**
  - `func Matches(query, candidate string) bool` — normalised (lower-case, accents folded, punctuation and the words `radio`/`fm` dropped) equality, or one contains the other as whole words. **Superseded by Task 3b: `Matches` is gone; matching is exact, or prefix for the full name.**
  - `type Finder struct` with `func New(dir string, client *http.Client, apiBase string) *Finder` (apiBase "" = resolve a mirror once via `all.api.radio-browser.info`, reuse until it fails).
  - `func (f *Finder) Logo(key, name, providerURL string, onFound func(path string)) string` — returns a cached local logo path ("" if none yet) immediately; if no cached result, starts one background job (deduped per key) that tries `providerURL` then Radio Browser and calls `onFound` on a hit. Never blocks.
  - Cache: `dir/radiologo.json` map key → `{path, miss_until}`, loaded once, written on change; logos `dir/<sha1>.img`.

- [ ] **Step 1:** Tests:
  - `TestCleanName`: `"NL| Radio Example FM"` → `("Radio Example FM","NL")`; `"Radio Example"` → `("Radio Example","")`.
  - `TestMatches`: `("Radio Example FM","RADIO EXAMPLE")` true; `("Example Radio","Example Other")` false; `("Example 1","Example 104.5 Rock")` false; `("Example Rock","Example Rock 104.5")` true.
  - `TestLogoNeverBlocks`: httptest server that sleeps 5 s → `Logo` returns "" in < 50 ms.
  - `TestLogoProviderFirst`: provider URL serves a PNG → `onFound` called with a path; Radio Browser server not hit.
  - `TestLogoRadioBrowserFallback`: provider 404, stub API returns `[{"name":"Radio Example","favicon":"<png url>","votes":10}]` → `onFound` called; second `Logo` call returns the path without any request.
  - `TestLogoMissCached`: stub returns `[]` → second call makes no request.
  - `TestLogoRejectsBadImages`: HTML body, 2 MiB body, 5000×5000 PNG → no `onFound`, recorded as miss.
- [ ] **Step 2:** `go test ./pkg/radiologo` → FAIL.
- [ ] **Step 3:** Implement. Radio Browser query: `GET {base}/json/stations/search?name=<clean>&countrycode=<country>&hidebroken=true&order=votes&reverse=true&limit=10`; first result where `Matches` and `favicon != ""`. HTTP client timeout 10 s; `io.LimitReader` 1 MiB + 1.
- [ ] **Step 4:** Tests PASS.
- [ ] **Step 5:** Commit `feat(radiologo): background station logo lookup`.

### Task 4: TS helpers (PMT probe, shared discontinuity marker)

**Files:**
- Create: `pkg/tsutil/pmt.go`; Move: `pkg/catchup/discontinuity.go` marker → `pkg/tsutil/discontinuity.go` (exported `NewMarker`, `(*Marker).Mark`, `Done`), catchup updated to use it.
- Test: `pkg/tsutil/pmt_test.go`; move the existing discontinuity tests along.

**Interfaces:**
- Produces:
  - `func AudioOnly(b []byte) (decided, audioOnly bool)` — parses PAT→PMT in `b`; `decided` false until a full PMT is seen; `audioOnly` = PMT has at least one stream and none of the video stream types 0x01, 0x02, 0x10, 0x1B, 0x24, 0x42, 0xEA.
  - `tsutil.Marker` as moved.

- [ ] **Step 1:** Tests: build tiny TS fixtures in Go (PAT + PMT packets): audio-only MP3 → `(true,true)`; H.264+AAC → `(true,false)`; only PAT → `(false,_)`; garbage → `(false,_)`.
- [ ] **Step 2:** `go test ./pkg/tsutil` → FAIL.
- [ ] **Step 3:** Implement; move the marker; `go test ./pkg/catchup` still PASS.
- [ ] **Step 4:** `go test ./pkg/tsutil ./pkg/catchup` → PASS.
- [ ] **Step 5:** Commit `feat(tsutil): PMT audio-only probe; share discontinuity marker`.

### Task 5: Generic stream transform hook in the session pump

**Files:**
- Modify: `pkg/session/manager.go` — extract the per-chunk body of the `streamToClients` loop (`fanOut`, `diskWrite`, probe taps) into `func (sm *SessionManager) emit(buffer *StreamBuffer, chunk []byte)`. Add `transform Transform` and `rawMarker *tsutil.Marker` to `StreamBuffer`; `startStream` sets `transform` from the factory (only when a client starts it, not reader-only). Loop: `if t := buffer.transform; t != nil && t.Write(chunk) { continue }`; otherwise, if a transform was set and has given up, pass the chunk through `rawMarker` (created on the first refusal) and `emit` it. `Close()` the transform when the pump returns.
- Create: `pkg/session/transform.go`
- Test: `pkg/session/transform_test.go`

**Interfaces:**
- Produces:
  - `type Transform interface { Write(chunk []byte) bool; Close() }` — `Write` takes ownership of `chunk` and returns false once the transform has given up (the session then emits raw from that chunk on, marking a discontinuity once). `Write` must never block.
  - `type TransformFactory func(streamID, streamType string, emit func([]byte)) Transform` — nil result = no transform. `emit` sends transformed output (or held raw bytes) to clients, disk buffer and taps.
  - `func (sm *SessionManager) SetTransformFactory(f TransformFactory)`

- [ ] **Step 1:** Tests with a fake Transform:
  - `TestTransformOutputReplacesRaw`: fake that emits `"X"+chunk` → clients get only transformed bytes.
  - `TestTransformGiveUpEmitsRawWithDiscontinuity`: fake returns false from the 3rd write → clients get raw chunks from then on, the first with the TS discontinuity flag set (via `tsutil.Marker`).
  - `TestTransformNotForReaderOnly`: catchup-reader-only start → factory not called.
  - `TestTransformSurvivesReconnect`: existing reconnect harness → one factory call, the same fake keeps receiving after the reconnect.
  - `TestTransformClosedWhenStreamStops`.
  - Existing `pkg/session` tests unchanged (no factory = old behaviour).
- [ ] **Step 2:** `go test ./pkg/session -run Transform` → FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** `go test -race ./pkg/session/...` → PASS.
- [ ] **Step 5:** Commit `feat(session): per-stream transform hook`.

### Task 6: pkg/radiocard (the radio Transform) and server wiring

**Files:**
- Create: `pkg/radiocard/radiocard.go`, `pkg/radiocard/detect.go`
- Modify: `pkg/server/server.go` — `setupRadioCard()` next to `setupErrorSlate()`; `pkg/slate` `PruneCache` also prunes `*.jpg`.
- Test: `pkg/radiocard/radiocard_test.go`, `pkg/server/radio_card_test.go`

**Interfaces:**
- Consumes: `session.Transform`, `session.TransformFactory`, `slate.Generator.CardImage`, `slate.Card`, `radiologo.Finder.Logo`, `tsutil.AudioOnly`.
- Produces:
  - `type Info struct { Radio bool; Name, LogoURL string }`
  - `type Cards interface { Available() bool; CardImage(slate.Card) (string, error) }`, `type Logos interface { Logo(key, name, providerURL string, onFound func(string)) string }` (test seams).
  - `func Factory(cards Cards, logos Logos, info func(streamID string) Info) session.TransformFactory` — nil transform unless `streamType == "live"` and `cards.Available()`.
  - `var command = exec.Command` (test seam for a fake ffmpeg script).
  - In `pkg/server`: `func (c *Config) radioInfo(streamID string) radiocard.Info` — from `c.liveChannel(id, false)`: `Radio = stream_type == "radio_streams"`, `Name` = channel name, `LogoURL` = raw `stream_icon`.

Behaviour:
- `info.Radio` → start ffmpeg on the first `Write`. Otherwise hold chunks (max 1.5 s or 512 KiB) feeding `tsutil.AudioOnly`; audio-only → start ffmpeg and feed it the held chunks; not audio-only or undecided → `emit` the held chunks raw and return false from then on.
- `Write` puts the chunk on a bounded channel (64 chunks) drained by a writer goroutine into ffmpeg's stdin; channel full → give up (return false). Never blocks the pump.
- Picture: alternate the normal and `Flipped` card each interval (Global Constraints); the flipped card is rendered on its first use. Read each card JPEG into memory once at start (`[]byte` in an `atomic.Pointer`); `onFound` renders the logo card, reads it once and swaps the pointer. A 1 s ticker writes the current bytes to the picture pipe (`ExtraFiles[0]`); ffmpeg args from Global Constraints. A stdout reader goroutine calls `emit`.
- Any ffmpeg error or exit → give up; held/queued chunks not yet emitted are dropped (the session marks a discontinuity). Logged once at warning level. Never restarted for this buffer.

- [ ] **Step 1:** Tests:
  - radiocard (fake ffmpeg script via `command`; fixtures built with Task 4 helpers): `TestRadioOutputIsFfmpegOutput`; `TestRadioGivesUpOnExit` (fake exits after 1 KiB → `Write` returns false); `TestRadioWriteNeverBlocks` (fake never reads stdin → 100 `Write`s return within 100 ms, then false); `TestRadioPictureSwitch` (fake records fd-3 bytes; after `onFound` the frames equal the logo card bytes; card file read once per picture); `TestRadioFlipsEveryInterval` (flip interval as a package var set to 50 ms in the test → frames alternate between the two card variants); `TestRadioDetectHoldsAtMost` (`live` without PMT → held bytes emitted raw within 1.6 s, no ffmpeg started); `TestRadioDetectAudioOnlyStarts`; `TestFactoryNilWhenUnavailable`.
  - server: catalog fixture with one `radio_streams` and one `live` channel → `radioInfo` Radio true/false, name, logo; missing channel → zero value.
- [ ] **Step 2:** `go test ./pkg/radiocard ./pkg/server -run Radio` → FAIL.
- [ ] **Step 3:** Implement. `setupRadioCard`: when `RadioCardEnabled` and the slate generator is available, `radiologo.New(filepath.Join(utils.SlateCacheDir(), "radiologo"), &http.Client{Timeout: 10 * time.Second}, "")`, `SetTransformFactory(radiocard.Factory(gen, finder, c.radioInfo))`; log ENABLED / DISABLED / unavailable like the slate bootstrap. `radiologo/` is not pruned. Write `radiologo.json` atomically (temp file + rename, as `loadImageSigningKey` does).
- [ ] **Step 4:** `go test -race ./...` → PASS; `golangci-lint run` clean (CI lint).
- [ ] **Step 5:** Commit `feat: radio station card`.

### Task 7: Live verification on the dev suite

- [ ] **Step 1:** Push the branch, `gh workflow run dev-build.yml --ref <branch>`; set the dev instance's image to the dev build with `RADIO_CARD_ENABLED=true` (Suite extraEnv), apply.
- [ ] **Step 2:** Play one `radio_streams` channel for 10 min through the dev instance; save output. Check with ffprobe: one video + one audio stream; first frame = icon card; audio max packet gap < 0.1 s; |last audio pts − last video pts| < 1 s.
- [ ] **Step 3:** Play a station with a Radio Browser hit on first play: a frame after the lookup shows the logo card, no reconnect.
- [ ] **Step 4:** Kill ffmpeg inside the container mid-play: audio continues.
- [ ] **Step 5:** Note results in the PR. No owner channel names in the PR text.

### Task 8: Suite toggle (Suite repo, separate PR)

**Files:**
- Modify: `server/src/schema/instance.js` — field `radioCardEnabled`, `envVar: "RADIO_CARD_ENABLED"`, boolean, default `"false"`, next to `errorSlateEnabled`, with `...PASS_THROUGH_DISABLES`; label "Radio station card", help "Show the station's logo and name as a picture on radio channels, so players without a radio mode don't show a black screen. Looks logos up on radio-browser.info."
- Test: the schema/reconcile tests that cover `errorSlateEnabled` env output.

- [ ] **Step 1:** Test: values `{radioCardEnabled: "true"}` → instance env has `RADIO_CARD_ENABLED=true`; pass-through → field disabled.
- [ ] **Step 2:** Run → FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit, push, draft PR in the Suite repo.
