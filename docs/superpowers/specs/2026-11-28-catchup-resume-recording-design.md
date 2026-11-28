# Resume a channel's recording, and keep rewind viewers on it — design

## Intent

Each live stream of a channel starts a fresh catchup recording
(`catchup.Manager.StartBuffer` stops and deletes the existing buffer of that
channel). When a channel's live stream stops and starts again shortly after
(a provider drop, a rewind that closed the paused stream to free the
provider connection, a player switching back to live), the minutes recorded
before the restart are thrown away. A player that then rewinds to them gets
the "no recording" slate.

Seen with a real player: a recording from 16:51 to 16:55 was replaced when the
channel restarted at 16:56:54; the player's next rewind to 16:53 found nothing.

A second problem shows up in the same situation. When a rewind reaches the end
of a stopped recording, the server hands the viewer over to the live channel.
Players read ahead from a recording and then idle, so the live delivery's 5 s
stall rule closes that viewer, and the player restarts its rewind from its
original start minute, which the replaced recording no longer holds. Giving
that live viewer a longer stall limit is not a fix: the pump would wait on it,
and the recording would stop meanwhile.

Builds on PR #84 (`catchup.Manager.Hold`: every read holds a buffer, and a
stopped buffer is deleted one grace after the stop or its last read).

## Goals

- When a channel's live stream starts while its previous recording still
  exists (stopped, inside its delete grace, or still read), the new stream
  continues that recording: the earlier minutes stay rewindable, with only a
  gap for the time nobody recorded.
- A rewind that reaches the end of a stopped recording keeps reading the
  recording: the channel's live stream restarts and continues that
  recording, and the viewer follows it as any rewind that catches up to live
  does. No hand-off to the live channel, so no 5 s stall cut, and the
  recording never waits on an idle viewer.
- Generic: the same rules for every player; nothing depends on which app
  connects.
- Stale cache files are still removed, and nothing leaves lingering files
  (owner constraint).

## Non-goals

- Filling the gap (nothing was recorded then).
- Keeping recordings longer than today's rules: the per-channel window
  (`CATCHUP_DURATION_HOURS`, two rotating files) and the delete grace stay.
- Resuming after the grace has deleted the files, or across restarts of the
  instance (`CleanupOldFiles` still clears the folder on start).

## Approaches

1. **Resume the existing DiskBuffer (chosen).** `StartBuffer` finds the
   channel's registered, stopped buffer and restarts writing on it: the
   current file becomes the previous one (as a rotation does) and a new
   current file is opened. One buffer object, the same two-file window and
   the same deletion rules; reads hold the same buffer object, so #84's
   `Hold` applies unchanged. The wall-clock index already handles a gap: a time in
   the gap maps to the last byte before it.
2. **Keep the old buffer next to the new one** (a list of buffers per
   channel, searched by time). More state, a second deletion path per
   channel, and a real risk of lingering files. Rejected.
3. **Append to the same file across the gap.** Byte-continuous but the
   MPEG-TS clock jumps inside one file, which some players handle badly, and
   the file can outgrow the rotation size. Rejected.

## Design

- Pull the promote/evict tail of `rotate()` (current → prev, new current
  segment, delayed removal of the evicted prev after `rotationGracePeriod`)
  into one helper used by both `rotate()` and the new `Restart`, so there is
  one rotation rule. Readers with an open handle keep reading an evicted file.
- `DiskBuffer.Restart() error`: only on a stopped buffer whose drain loop has
  finished (`DrainDone` closed). It promotes/evicts through that helper —
  except when the current file is empty (`total == 0`), where it reuses it,
  so a flapping provider cannot push older minutes out — creates a fresh
  `writeCh` and `drainDone`, clears `stopped` and `rotateFailing`, and starts
  a new drain loop. On any failure the buffer stays stopped and
  `StartBuffer` falls back to today's behaviour (delete and start fresh).
- `StartBuffer(id)` (which already cancels a pending grace): if the
  registered buffer for `id` is stopped and its drain loop has finished,
  `Restart` it instead of deleting it; if the drain loop has not finished
  yet, fall back to today's behaviour. A buffer still writing cannot happen
  (one live stream per channel).
- **Rewind reaches the end of a stopped recording** (`xtreamStreamTimeshift`,
  today the `c.multiplexedStream(ctx, liveURL)` hand-off): instead, start the
  channel's live stream through the normal start (a slot, or refused with
  `IN_USE` as any live start) so that it resumes the same buffer, and keep
  serving this viewer from the buffer. The viewer stays a catchup reader
  (counts as watching, idle limit = pause grace), so the pump never waits on
  it. Order matters: the viewer's earlier `BeginCatchupRead` was a no-op (no
  active stream), so one `SessionManager` call must start the stream and
  register the viewer as its reader together, under the stream lock, before
  any "last viewer gone" check can stop it. That call reuses RequestStream's
  start path (slot via `acquirePolite`, `IN_USE` refusal, catchup buffer via
  `StartBuffer`) by extracting the shared part, not a parallel copy; it
  returns the reader's `end` like `BeginCatchupRead`. If the start is
  refused, end the response (the viewer's bytes have already gone out; the
  player retries).
- `serveFromCatchupBuffer` must keep tailing the same buffer across a
  `Restart`. `Restart` normally rotates to a new current file (it reuses the
  current file only when that is empty). Today `streamFileSegment` captures
  `DrainDone` once; instead, at EOF it re-reads `buf.DrainDone()` and
  `buf.FilePath()`: a closed drain-done on a buffer that has been restarted
  means "wait for more", and a changed current file means "continue there",
  as for a size rotation.
- Deletion stays single-owner in the catchup manager: the resumed buffer is
  the same object, so holds, grace and `Cleanup` apply as before. `Delete`
  already removes both files.
- No-lingering-files check: every file a buffer ever opened is either its
  current, its prev, or an evicted prev with a scheduled removal; tests
  assert the folder holds only those after resume, rotation, grace and
  Cleanup.

## Left to the builder

- Names; whether `Restart` takes the start time or reads the clock.
- Logging: one INFO line "resumed recording of <channel> (gap Xs)".
- Tests: catchup — stop → restart within grace keeps the old file as prev and
  answers `FileForTime` for a pre-gap time; restart while held; restart then
  grace/Cleanup leaves no files; a size rotation after a restart evicts and
  removes correctly. Session/server — a live restart of a channel within the
  grace keeps an earlier minute rewindable (the reported sequence); a rewind
  that reaches the end of a stopped recording restarts the channel and keeps
  receiving data without a hand-off, while a client that reads ahead then
  idles longer than 5 s is not cut; with every slot watched, that restart is
  refused and the response ends; no extra upstream connection is opened.
