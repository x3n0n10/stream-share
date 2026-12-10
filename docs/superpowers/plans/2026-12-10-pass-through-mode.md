# Pass-through Mode Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Pass selected provider account fields on in the player login answer, and add a `PASS_THROUGH` switch that makes an instance a raw media proxy reporting the provider's real `max_connections`.

**Architecture:** One config field, overridden once at config load (`ProxyConfig.ApplyPassThrough`). The login `user_info` block is built by one function from the cached account info. Media goes through one branch in `xtreamStream` that calls a raw proxy which rewrites HLS manifests and streams everything else. That proxy shares its tail with `assetProxy`.

**Tech Stack:** Go 1.27 (vendored modules), gin, cobra/viper; Suite: Node (JS schema).

**Spec:** `docs/superpowers/specs/2026-12-10-pass-through-mode-design.md`

## Global Constraints

- Build and test with `-mod=vendor`: `go test -mod=vendor ./...`. No new dependencies.
- `gofmt -l pkg/ cmd/` prints nothing; golangci-lint (errcheck) passes: `docker run --rm -v "$PWD":/app -w /app -e GOFLAGS=-mod=vendor golangci/golangci-lint:latest golangci-lint run ./...`. Use `_ = x.Close()` / `_, _ = w.Write(...)` idioms, in tests too.
- Normal mode (switch off) behaves exactly as today except the login `user_info` fields.
- Fixed login message, verbatim: `This connection is offered to you by StreamShare.`
- No provider address, port, username or password in any login answer or media response.
- Nothing private in code, tests, commits or PR text: use `provider.example`, "Channel X".
- Implementers stage their changes and do not commit; the controller runs `/simplify` and commits (commit hook). Commit author is set per repo already.

## Review Focus

1. Provider answers a live request with a 302 to another host: the player must get the stream, never a `Location` header with the provider's host or credentials. Test in Task 3.
2. A live `.m3u8` whose segment lines are absolute provider URLs: every URI in the body served to the player points at StreamShare, none at the provider host. Test in Task 3.
3. Account cache empty at login (provider not fetched yet): login still answers 200 with stand-in values, and does not contact the provider. Test in Task 2.
4. Provider reports no expiry (`ExpiresAt` nil) or no limit (`MaxConnections` 0): `exp_date` is JSON `null`; `max_connections` is `"1"` even with the switch on. Test in Task 2.
5. Pass-through instance receives a fallback request from another instance: it is rejected, because `FailoverKey` is cleared. Test in Task 1.

---

### Task 1: `PASS_THROUGH` setting and config-load override

**Files:**
- Modify: `pkg/config/config.go` (field on `ProxyConfig`, method)
- Modify: `cmd/root.go` (flag next to `provider-max-connections`; set field; call override after `conf` is built, before `server.NewServer`)
- Test: `pkg/config/config_test.go` (create)

**Interfaces:**
- Produces: `ProxyConfig.PassThrough bool`; `func (c *ProxyConfig) ApplyPassThrough()`. When `PassThrough` is false it does nothing. When true it disables the features and logs one fixed line: `log.Printf("[stream-share] Pass-through mode ON: catchup, error slates, VOD cache, failover, tech probe, Discord and provider connection arbitration are off")`.

- [ ] **Step 1: Write the failing tests**

```go
func TestApplyPassThroughOff(t *testing.T) {
	c := &ProxyConfig{CatchupEnabled: true, FailoverKey: "k", ProviderMaxConnections: 2}
	c.ApplyPassThrough()
	if !c.CatchupEnabled || c.FailoverKey != "k" || c.ProviderMaxConnections != 2 { t.Fatal("config changed with switch off") }
}

func TestApplyPassThroughOn(t *testing.T) {
	c := &ProxyConfig{PassThrough: true, CatchupEnabled: true, ErrorSlateEnabled: true,
		VODCacheEnabled: true, FailoverInstances: "a", FailoverKey: "k",
		StreamTechProbeEnabled: true, DiscordBotToken: "t", ProviderMaxConnections: 2}
	c.ApplyPassThrough()
	if c.CatchupEnabled || c.ErrorSlateEnabled || c.VODCacheEnabled || c.FailoverInstances != "" ||
		c.FailoverKey != "" || c.StreamTechProbeEnabled || c.DiscordBotToken != "" || c.ProviderMaxConnections != -1 {
		t.Fatalf("not all features off: %+v", c)
	}
}
```

- [ ] **Step 2: Run, expect FAIL** (`undefined: PassThrough`): `go test -mod=vendor ./pkg/config/`
- [ ] **Step 3: Implement** the field (doc comment: raw proxy, see spec), `ApplyPassThrough`, flag `--pass-through` (default false, help: "Plain proxy: every client connection gets its own provider connection; turns off catchup, slates, VOD cache, failover, tech probe, Discord and connection arbitration, and reports the provider's real connection limit to players"), `PassThrough: viper.GetBool("pass-through")`, and in root.go `conf.ApplyPassThrough()` right after `conf` is built.
- [ ] **Step 4: Run, expect PASS**; also `go build -mod=vendor ./...`.
- [ ] **Step 5: Stage** `pkg/config/ cmd/root.go`.

### Task 2: Login `user_info` from provider account info

**Files:**
- Create: `pkg/server/login_info.go`
- Modify: `pkg/server/xtream_handlers_api.go` (replace the literal `user_info` map in `xtreamPlayerAPI` with the new function)
- Test: `pkg/server/login_info_test.go`

**Interfaces:**
- Consumes: `ProxyConfig.PassThrough` (Task 1); `c.providerAccountCached() providerInfoSnapshot` (`Info *xtreamapi.AccountInfo`, nil when empty).
- Produces: `func (c *Config) loginUserInfo(now time.Time) map[string]interface{}`.

Values (spec table). Strings for numbers and booleans as today (`"1"`/`"0"`), dates as Unix-seconds strings:
- `username`, `password`: `c.User.String()`, `c.Password.String()` (as today)
- `auth` `"1"`; `active_cons` `"0"`; `message` the fixed text; `allowed_output_formats` `[]string{"m3u8","ts"}`
- cache has info: `status` = `Info.Status`; `is_trial` = `"1"`/`"0"`; `created_at` = Unix of `Info.CreatedAt`, or `now` when nil; `exp_date` = Unix of `Info.ExpiresAt`, or `nil` (JSON null) when nil
- cache empty: today's stand-ins: `status` `"Active"`, `is_trial` `"0"`, `created_at` now, `exp_date` now + 365 days
- `max_connections`: `strconv.Itoa(Info.MaxConnections)` only when `PassThrough` and info present and `MaxConnections > 0`; otherwise `"1"`

- [ ] **Step 1: Write failing tests** using `providerConfigWith(info)` from `handlers_provider_test.go` (set `c.ProxyConfig.User`/`Password` as the type requires):
  - `TestLoginUserInfoFromProvider`: info `{Status:"Expired", IsTrial:true, ExpiresAt:2027-01-01, CreatedAt:2025-01-01, MaxConnections:2, ActiveConnections:5, Message:"provider text"}`, switch off → `status=="Expired"`, `is_trial=="1"`, `exp_date==strconv.FormatInt(exp.Unix(),10)`, `created_at` likewise, `max_connections=="1"`, `active_cons=="0"`, `auth=="1"`, `message==fixed text`.
  - `TestLoginUserInfoPassThroughLimit`: same info, `PassThrough: true` → `max_connections=="2"`.
  - `TestLoginUserInfoUnreportedLimit`: `PassThrough: true`, `MaxConnections:0` → `"1"`.
  - `TestLoginUserInfoNoExpiry`: `ExpiresAt:nil` → key present, value `nil`.
  - `TestLoginUserInfoEmptyCache`: `providerInfo: &providerInfoState{}` → `status=="Active"`, `exp_date==now+365d` (Unix string), `max_connections=="1"`. A provider `httptest.Server` that fails the test on any hit proves no fetch happens.
  - `TestPlayerAPILoginUsesUserInfo`: drive `xtreamPlayerAPI` with no `action` through a gin test context (pattern in `catalog_disk_test.go:116`) and check that the JSON `user_info.message` is the fixed text and `server_info` still has `timezone: "UTC"`.
- [ ] **Step 2: Run, expect FAIL**: `go test -mod=vendor ./pkg/server/ -run 'LoginUserInfo|PlayerAPILogin'`
- [ ] **Step 3: Implement** `loginUserInfo` and use it in `xtreamPlayerAPI`. Leave `server_info` and the `nowUnix` / `expDate` used there as they are (drop `expDate` if nothing else uses it).
- [ ] **Step 4: Run, expect PASS**, then the whole package: `go test -mod=vendor ./pkg/server/`.
- [ ] **Step 5: Stage.**

### Task 3: Raw media path in pass-through mode

**Files:**
- Create: `pkg/server/pass_through.go`
- Modify: `pkg/server/xtream_handlers_stream.go` (`xtreamStream`: first statement `if c.PassThrough { c.passThroughStream(ctx, oriURL); return }`)
- Modify: `pkg/server/image_proxy.go` (move the "manifest → rewrite, else stream" tail of `assetProxy` into the shared helper below; `assetProxy` calls it)
- Test: `pkg/server/pass_through_test.go`

**Interfaces:**
- Consumes: `ProxyConfig.PassThrough`; `c.openUpstream(ctx, *url.URL) (*http.Response, error)`; `writeUpstreamResponse`; `c.rewriteM3U8`.
- Produces:
  - `func (c *Config) writeProxied(ctx *gin.Context, resp *http.Response, target *url.URL, isVOD bool)`: the moved `assetProxy` tail. A manifest (content type contains `mpegurl`, or the target path ends in `.m3u8`) is buffered and rewritten against `resp.Request.URL` (fallback `target`), with `Content-Length` reset. Anything else goes to `writeUpstreamResponse(ctx, resp, isVOD)`.
  - `func (c *Config) passThroughStream(ctx *gin.Context, oriURL *url.URL)`: `openUpstream`; on error, 502 Bad Gateway (logged with `utils.MaskURL`); else `defer Close` and `writeProxied(ctx, resp, oriURL, isVODPath(oriURL.Path))`.

`xtreamStream` is the only new branch, and it covers live, the bare route and `/play/`. Timeshift (`proxyTimeshift`) and movie/series (`streamVODWithCache`) already proxy raw once Task 1 turns catchup and the VOD cache off, so they get no branch. `m3u8ReverseProxy` (M3U-provider mode) stays as it is.

- [ ] **Step 1: Write failing tests.** Fake provider = `httptest.Server`. Config with `PassThrough: true`, `XtreamBaseURL` = provider URL, and the routes from `routes.go` mounted on a gin engine (pattern: `own_switch_test.go:51-89`). Clients call the front server.
  - `TestPassThroughEachRequestOwnUpstream` (table: different channels / same channel): the same user opens two streams. The fake provider is driven by a channel, with no sleeps: write a chunk, `Flush()`, wait on `<-next` (pattern: `droppingUpstream` in `reconnect_test.go`). After the second stream opens, push one more chunk to the first and read it with a short read deadline, so the first stream is not cut. The provider counted 2 requests.
  - `TestPassThroughFollowsRedirect`: the provider answers `302 Location: <second server>/x.ts?username=secretuser`; the second server serves `TS-BYTES`. The player gets 200 and `TS-BYTES`, no `Location` header, and the body and headers do not contain the provider host or `secretuser`.
  - `TestPassThroughRewritesManifest`: the provider answers a live `.m3u8` with `Content-Type: application/vnd.apple.mpegurl` and an absolute segment line `http://<provider host>/hls/abc/seg1.ts`. The response body does not contain the provider host, and the segment line starts with the front server's base URL.
  - `TestPassThroughWithoutSessionManager`: the config has a nil session manager, and a live request still succeeds.
- [ ] **Step 2: Run, expect FAIL**: `go test -mod=vendor ./pkg/server/ -run 'PassThrough'`
- [ ] **Step 3: Implement** `writeProxied` (move, don't copy), `passThroughStream`, and the `xtreamStream` branch.
- [ ] **Step 4: Run, expect PASS**, then `go test -mod=vendor ./...` (the existing `/img` asset-proxy tests must pass unchanged), `gofmt -l pkg/ cmd/`, golangci-lint.
- [ ] **Step 5: Stage.**

### Task 4: Suite field (repo `stream-share-suite`, separate PR)

Run after the stream-share PR is merged and an image with `PASS_THROUGH` exists.

**Files:**
- Modify: `server/src/schema/instance.js` (new field next to `fallbacks`)
- Modify: the fallback picker source (find it from `FallbackPicker` in `web/src/components/`) and the server code that lists fallback candidates, so pass-through instances are left out
- Test: the existing schema / render tests next to these files (follow their pattern)

**Interfaces:**
- Produces: field `{ key: "passThrough", envVar: "PASS_THROUGH", label: "Pass-through (plain proxy)", type: <the schema's boolean type>, default: false, group: "Failover" }`, with help: "Every viewer connection gets its own provider connection, and players see the provider's real connection limit. Turns off catchup, error slates, VOD cache, fallbacks (both ways), tech probe, Discord and connection limits on this instance." The instance list labels a pass-through instance "pass-through".

- [ ] **Step 1: Failing tests**: the rendered env contains `PASS_THROUGH=true` when the field is on and no `PASS_THROUGH` line when it's off (match how other booleans render). Fallback candidates exclude an instance with `passThrough: true`.
- [ ] **Step 2: Run, expect FAIL** (repo's test command from `package.json`).
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS.**
- [ ] **Step 5: Stage.**

### Final verification (controller, on the dev suite)

- Build a `:dev` image of this branch (`gh workflow run dev-build.yml --ref feat/pass-through`). Instance A, the owner's instance that holds the two-connection account, runs that image with `PASS_THROUGH=true`. The owner switches it, since it isn't on the dev suite. Instance B on the dev suite points at A without `PROVIDER_MAX_CONNECTIONS`.
- A's login answer: the fixed message, the provider's expiry, `max_connections` `"2"`.
- Two viewers on B, on different channels: both keep streaming for 40 s. A's viewers: none listed (expected).
- A third channel on B: B refuses or queues it within its slot limit of 2.
