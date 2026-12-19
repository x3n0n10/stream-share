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

package session

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lucasduport/stream-share/pkg/catchup"
	"github.com/lucasduport/stream-share/pkg/database"
	"github.com/lucasduport/stream-share/pkg/provider"
	"github.com/lucasduport/stream-share/pkg/tsutil"
	"github.com/lucasduport/stream-share/pkg/types"
	"github.com/lucasduport/stream-share/pkg/utils"
)

// SessionManager handles user sessions and stream multiplexing.
// Lock ordering (always acquire in this order to avoid deadlock):
//
//	userLock → streamLock
type SessionManager struct {
	userSessions       map[string]*types.UserSession   // username -> session
	streamSessions     map[string]*types.StreamSession // streamID -> session
	streamBuffers      map[string]*StreamBuffer        // streamID -> buffer
	transformFactory   TransformFactory                // nil: streams pass through (guarded by streamLock)
	db                 *database.DBManager
	tempLinks          map[string]*types.TemporaryLink // token -> temp link
	userLock           sync.RWMutex
	streamLock         sync.RWMutex
	tempLinkLock       sync.RWMutex
	cleanupInterval    time.Duration
	sessionTimeout     time.Duration
	streamTimeout      time.Duration
	tempLinkTimeout    time.Duration
	vodCacheStaleAge   time.Duration
	slateCacheDir      string        // dir holding rendered slate clips; "" disables slate pruning
	slateStaleAge      time.Duration // prune slate clips not modified within this; 0 disables
	clientStallTimeout time.Duration // drop a multiplexed client whose buffer stays full this long
	pauseStallTimeout  time.Duration // close any client of a recorded stream whose buffer stays full this long
	httpClient         *http.Client
	stopChan           chan struct{} // closed by Stop() to terminate background goroutines
	catchupManager     *catchup.Manager
	nameResolver       func(streamID string) (string, bool) // optional channel-name lookup for logs

	// Error slate: when the upstream fails before delivering a byte, live
	// viewers are shown a rendered explanation instead of a dropped connection,
	// while the pump keeps retrying the provider. slateProvider is nil when the
	// feature is disabled or ffmpeg is unavailable.
	slateProvider SlateProvider
	// providerSlots arbitrates provider connections with other consumers
	// (VOD cache downloads); nil grants every stream at once.
	providerSlots *provider.Arbiter
	errorCatalog  *Catalog
	slateRetryMax time.Duration
	// slotWait bounds how long a live start waits for a slot about to free:
	// the viewer's previous channel, or a leaving guest (see acquirePolite).
	slotWait time.Duration
	// vodLeft is told when a viewer switched away from a VOD view (see
	// SetVODLeftHook). Guarded by streamLock.
	vodLeft func(streamID string)
	// failoverTargets lists the fallback instances for a live channel start
	// (nil: no failover). failoverOwnTimeout and failoverPeerTimeout bound
	// the own and each fallback dial: with slotWait and one fallback, a start
	// stays under the handler's 8 s start window (upstreamReadyTimeout).
	failoverTargets     func(streamID string) []FailoverTarget
	failoverOwnTimeout  time.Duration
	failoverPeerTimeout time.Duration
	// limitRetryWait is the pause before the own provider is asked again
	// after a connection limit answer, inside failoverOwnTimeout (see dialOwn).
	limitRetryWait time.Duration
	// reconnectBackoff is the wait before the first redial of a protected
	// stream whose upstream ended; it doubles per attempt (see reconnect).
	reconnectBackoff time.Duration

	// pauseGrace controls how long a catchup-enabled live stream keeps its
	// upstream connection (and disk recording) alive after its last viewer
	// disconnects, so a TiviMate "pause" followed by a timeshift-based resume
	// has continuous buffered content with no gap. 0 disables the behavior
	// (streams stop immediately, as before). Guarded by streamLock.
	pauseGrace   time.Duration
	pendingStops map[string]chan struct{} // streamID -> cancel channel for a scheduled stop

	// vodViewTimers holds grace timers that delay tearing down a synthetic VOD
	// view after its last range request. Cached VOD is served via many short
	// Range requests with gaps between them while the player drains its buffer;
	// without a grace window the synthetic session would flicker out of /status
	// between requests. A new request cancels the pending timer. Keyed by
	// streamID + "\x00" + username. Guarded by its own mutex.
	vodViewTimersMu sync.Mutex
	vodViewTimers   map[string]*time.Timer
	// vodHistoryIDs maps an active VOD view (streamID + "\x00" + username) to its
	// open stream_history row id, so the row is written once per viewing session
	// (not once per Range request) and closed when the view ends. Guarded by
	// vodViewTimersMu.
	vodHistoryIDs map[string]int64
	// vodHistoryTitles holds the title wanted on each open VOD history row, so
	// a row first written with a fallback title (the raw id) is corrected once
	// a later request resolves the real one. Guarded by vodViewTimersMu.
	vodHistoryTitles map[string]string

	// liveHistoryIDs maps an active live viewer (streamID + "\x00" + username) to
	// its open stream_history row id. A row is opened when a user starts watching
	// a live stream (including multiplexed co-viewers) and closed when that user
	// leaves, so durations reflect actual watch time. Guarded by liveHistoryMu.
	// A sentinel value of 0 means "insert in flight" (see recordLiveHistory).
	liveHistoryMu  sync.Mutex
	liveHistoryIDs map[string]int64

	// clientSeq numbers stream connections so each gets a unique client key.
	clientSeq atomic.Uint64
}

// Stream multiplexing tuning.
//
// The upstream is read once and fanned out to every client attached to the same
// stream. Delivery is back-pressured: the pump does not advance to the next
// upstream chunk until every client has accepted the current one (or been
// dropped). With a single client this reproduces a direct proxy — the upstream
// read rate is gated by how fast that client drains, so TCP back-pressure flows
// all the way to the provider and the stream stays smooth. With multiple clients
// the pump runs at the rate of the slowest healthy client; the per-client buffer
// absorbs jitter, and a client that stalls longer than clientStallTimeout is
// dropped so it cannot freeze the shared connection for everyone else.
//
// A stream recorded to a disk buffer (catchup) never waits long on a viewer:
// any client, sole or not, whose buffer stays full past pauseStallTimeout is
// closed, so a pausing TiviMate (which stops reading once its own buffer is
// full) cannot freeze the pump and the recording. Its leaving while full
// marks the stream paused (see RemoveClient and lastViewerGone).
const (
	streamChunkSize           = 128 * 1024       // upstream read size
	clientBufferChunks        = 32               // per-client jitter buffer (~4MB)
	defaultClientStallTimeout = 30 * time.Second // default for SessionManager.clientStallTimeout
	defaultPauseStallTimeout  = 5 * time.Second  // default for SessionManager.pauseStallTimeout
)

// streamClient is a single viewer connection attached to a StreamBuffer. One
// user can hold several (e.g. two devices on the same account), so clients are
// keyed by a per-connection key, not by username.
type streamClient struct {
	ch       chan []byte   // buffered video chunks awaiting the HTTP writer
	done     chan struct{} // closed once when the client leaves or is dropped
	key      string        // per-connection key (see newStreamClient)
	user     string        // owning username, for viewer accounting and logs
	doneOnce sync.Once
}

// close signals the client to terminate. Safe to call multiple times and from
// either the HTTP side (client disconnected) or the pump (slow-client drop).
func (c *streamClient) close() {
	c.doneOnce.Do(func() { close(c.done) })
}

// StreamBuffer fans a single upstream connection out to multiple clients.
type StreamBuffer struct {
	streamID    string
	upstreamURL string
	active      bool

	// Attached clients, keyed by per-connection client key.
	clients     map[string]*streamClient
	clientsLock sync.RWMutex

	// Stop signal for the upstream pump.
	stopChan chan struct{}
	stopOnce sync.Once

	// Optional disk buffer for local catchup (nil when catchup is disabled),
	// and its writer bound to this stream's run of it (see DiskBuffer.Writer).
	diskBuffer *catchup.DiskBuffer
	diskWrite  func([]byte)

	// probeTaps are one-shot listeners that sample bytes already flowing through
	// this buffer's upstream pump (e.g. for technical stream-info probing),
	// without opening any additional connection to the provider.
	probeTaps     []*probeTap
	probeTapsLock sync.Mutex

	// transform, when set, rewrites the stream (see Transform). Once it has
	// given up (gaveUp), rawMarker marks the raw stream's discontinuity, set
	// only if the transform had emitted output (transformOut): a raw stream
	// from the start has no clock jump. emitMu serialises emit: the transform
	// calls it from its own goroutine.
	transform    Transform
	transformOut atomic.Bool
	gaveUp       bool
	rawMarker    *tsutil.Marker
	emitMu       sync.Mutex

	// ready is closed once the pump knows whether the upstream came up, so the
	// HTTP handler can decide what to send before it commits to a 200. startErr
	// is nil on success and set when the upstream failed before delivering any
	// byte. slateOK records whether this stream type may be replaced by an error
	// slate (live/timeshift only — VOD is served over byte ranges).
	ready      chan struct{}
	readyOnce  sync.Once
	startErrMu sync.Mutex
	startErr   *UpstreamError
	slateOK    bool

	// slating is true while the pump serves the error slate.
	slating atomic.Bool
	// failover marks a household live stream that may be served by a
	// fallback instance when the own provider cannot start it.
	failover bool
	// ownSlot is true while the pump holds an own-provider lease.
	ownSlot atomic.Bool
	// ownErr is why the own provider is failing this stream (error slate, or
	// a fallback serving after an own-provider error); nil when it is not.
	ownErr atomic.Pointer[UpstreamError]
	// takeover: this start stopped the same viewer's previous stream, which
	// held the own slot, so waiting for that slot beats a fallback.
	takeover bool

	// Catchup readers of this channel's disk buffer, per user (see
	// BeginCatchupRead); they count as watching. readersMu is a leaf lock.
	readersMu sync.Mutex
	readers   map[string]int

	// lastStallAt is when a household client last left while its buffer was
	// full (unix nanos, 0 = never). paused is set when the last viewer left
	// within a pause grace of such a stall: the stream keeps its slot.
	lastStallAt atomic.Int64
	paused      atomic.Bool
}

// noteStall records that user stopped taking data; only a household
// viewer's stall can pause the stream (see lastViewerGone).
func (b *StreamBuffer) noteStall(user string) {
	if isHousehold(user) {
		b.lastStallAt.Store(time.Now().UnixNano())
	}
}

// clearPause forgets a pause and the stall behind it, so an old stall cannot
// turn a later real stop into a pause.
func (b *StreamBuffer) clearPause() {
	b.paused.Store(false)
	b.lastStallAt.Store(0)
}

// bareID is a stream or channel id without its file extension.
func bareID(s string) string { return strings.TrimSuffix(s, path.Ext(s)) }

// hasReaders reports whether anyone reads this channel's catchup buffer.
func (b *StreamBuffer) hasReaders() bool {
	b.readersMu.Lock()
	defer b.readersMu.Unlock()
	return len(b.readers) > 0
}

// protected reports whether a paused viewer or a catchup reader keeps this
// stream with no live clients.
func (b *StreamBuffer) protected() bool { return b.paused.Load() || b.hasReaders() }

// hasReader reports whether username reads this channel's catchup buffer.
func (b *StreamBuffer) hasReader(username string) bool {
	b.readersMu.Lock()
	defer b.readersMu.Unlock()
	return b.readers[username] > 0
}

// hasReaderOtherThan reports whether a user other than username reads this
// channel's catchup buffer.
func (b *StreamBuffer) hasReaderOtherThan(username string) bool {
	b.readersMu.Lock()
	defer b.readersMu.Unlock()
	for user := range b.readers {
		if user != username {
			return true
		}
	}
	return false
}

// markReady records the upstream outcome and releases anyone waiting on Ready.
// Only the first call counts: later transitions (e.g. a mid-stream failure) must
// not retroactively change what the handler already decided.
func (b *StreamBuffer) markReady(err *UpstreamError) {
	b.readyOnce.Do(func() {
		b.startErrMu.Lock()
		b.startErr = err
		b.startErrMu.Unlock()
		close(b.ready)
	})
}

// Ready returns a channel closed once the upstream outcome is known.
func (b *StreamBuffer) Ready() <-chan struct{} { return b.ready }

// StartError returns the upstream failure recorded before any byte was
// delivered, or nil if the stream started successfully.
func (b *StreamBuffer) StartError() *UpstreamError {
	b.startErrMu.Lock()
	defer b.startErrMu.Unlock()
	return b.startErr
}

// probeTap collects up to maxBytes of upstream data fed to it by the pump, then
// closes done. Safe for concurrent feed (from the pump goroutine) and snapshot
// (from whoever requested the sample), even after a timeout races a feed.
type probeTap struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	maxBytes  int
	done      chan struct{}
	closeOnce sync.Once
}

func newProbeTap(maxBytes int) *probeTap {
	return &probeTap{maxBytes: maxBytes, done: make(chan struct{})}
}

func (t *probeTap) feed(chunk []byte) {
	select {
	case <-t.done:
		return
	default:
	}
	t.mu.Lock()
	if t.buf.Len() < t.maxBytes {
		t.buf.Write(chunk)
	}
	full := t.buf.Len() >= t.maxBytes
	t.mu.Unlock()
	if full {
		t.closeOnce.Do(func() { close(t.done) })
	}
}

func (t *probeTap) snapshot() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]byte, t.buf.Len())
	copy(out, t.buf.Bytes())
	return out
}

// NewSessionManager creates a new session manager
func NewSessionManager(db *database.DBManager) *SessionManager {
	manager := &SessionManager{
		userSessions:        make(map[string]*types.UserSession),
		streamSessions:      make(map[string]*types.StreamSession),
		streamBuffers:       make(map[string]*StreamBuffer),
		tempLinks:           make(map[string]*types.TemporaryLink),
		db:                  db,
		cleanupInterval:     24 * time.Hour,
		sessionTimeout:      30 * time.Minute,
		streamTimeout:       2 * time.Minute,
		tempLinkTimeout:     24 * time.Hour,
		vodCacheStaleAge:    24 * time.Hour,
		clientStallTimeout:  defaultClientStallTimeout,
		pauseStallTimeout:   defaultPauseStallTimeout,
		slotWait:            1 * time.Second,
		failoverOwnTimeout:  3 * time.Second,
		failoverPeerTimeout: 3 * time.Second,
		limitRetryWait:      1500 * time.Millisecond,
		reconnectBackoff:    time.Second,
		pendingStops:        make(map[string]chan struct{}),
		vodViewTimers:       make(map[string]*time.Timer),
		vodHistoryIDs:       make(map[string]int64),
		vodHistoryTitles:    make(map[string]string),
		liveHistoryIDs:      make(map[string]int64),
		stopChan:            make(chan struct{}),
		httpClient: &http.Client{
			// No global Timeout: long-running streams must not be cut after 60s
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 20,
				IdleConnTimeout:     90 * time.Second,
				ForceAttemptHTTP2:   false, // avoid HTTP/2 flow control stalls with IPTV providers
				DisableCompression:  true,  // avoid gzip on video streams
			},
		},
	}

	// Start cleanup routine (stopped by Stop())
	go manager.cleanupRoutine()

	return manager
}

// Stop terminates all background goroutines started by the session manager.
func (sm *SessionManager) Stop() {
	close(sm.stopChan)

	sm.vodViewTimersMu.Lock()
	for key, t := range sm.vodViewTimers {
		t.Stop()
		delete(sm.vodViewTimers, key)
	}
	sm.vodViewTimersMu.Unlock()
}

// SetCatchupManager attaches a catchup manager for local disk buffering of live streams.
func (sm *SessionManager) SetCatchupManager(m *catchup.Manager) {
	sm.catchupManager = m
}

// SetNameResolver attaches a channel-name lookup used to label streams in logs.
func (sm *SessionManager) SetNameResolver(f func(streamID string) (string, bool)) {
	sm.nameResolver = f
}

// streamLabel formats a stream for logging as "Channel Name (Stream <id>)",
// falling back to "Stream <id>" when no name is known. The id is reported
// without its file extension for readability.
func (sm *SessionManager) streamLabel(streamID string) string {
	id := bareID(streamID)
	if sm.nameResolver != nil {
		if name, ok := sm.nameResolver(streamID); ok && strings.TrimSpace(name) != "" {
			return fmt.Sprintf("%s (Stream %s)", strings.TrimSpace(name), id)
		}
	}
	return fmt.Sprintf("Stream %s", id)
}

// sessionSweepInterval controls how often idle sessions and streams are reaped.
// It is deliberately short so a stalled viewer that halts its stream's pump
// releases the shared upstream connection promptly (within streamTimeout of going
// idle), rather than waiting for the daily cache sweep.
const sessionSweepInterval = 30 * time.Second

// cleanupRoutine reaps idle sessions/streams on a short cadence and expired
// links/VOD cache on the (daily) cleanupInterval. It exits when stopChan closes.
func (sm *SessionManager) cleanupRoutine() {
	sessionTicker := time.NewTicker(sessionSweepInterval)
	defer sessionTicker.Stop()
	cacheTicker := time.NewTicker(sm.cleanupInterval)
	defer cacheTicker.Stop()

	// Run cache maintenance shortly after startup as well as on the daily ticker,
	// so a container that restarts more often than once a day is not left with an
	// ever-growing cache. The short delay lets bootstrap finish applying config
	// (stale ages, slate dir) before the first pass.
	initial := time.NewTimer(30 * time.Second)
	defer initial.Stop()

	for {
		select {
		case <-sm.stopChan:
			return
		case <-sessionTicker.C:
			sm.cleanupExpiredSessions()
			sm.cleanupUnusedStreams()
		case <-initial.C:
			sm.runCacheMaintenance()
		case <-cacheTicker.C:
			sm.runCacheMaintenance()
		}
	}
}

// cleanupExpiredSessions removes inactive user sessions
func (sm *SessionManager) cleanupExpiredSessions() {
	threshold := time.Now().Add(-sm.sessionTimeout)

	// Collect (username, streamID) pairs to close after releasing the locks, so
	// the history DB round-trips don't run while holding userLock.
	type departed struct{ username, streamID string }
	var toClose []departed

	sm.userLock.Lock()
	for username, session := range sm.userSessions {
		if session.LastActive.Before(threshold) {
			// LastActive only moves on new requests, so a user still connected
			// to a live stream (one long viewing, no zapping) or reading its
			// catchup buffer is not idle.
			if len(sm.userConnections(username)) > 0 || sm.userReading(username) {
				continue
			}
			utils.InfoLog("Session expired for user %s (inactive for %s)",
				username, utils.HumanDuration(time.Since(session.LastActive)))

			// If user was watching a stream, remove from viewers
			if session.StreamID != "" {
				streamID := session.StreamID
				sm.streamLock.Lock()
				if streamSession, exists := sm.streamSessions[streamID]; exists {
					if !streamSession.RemoveViewer(username) && streamSession.Active {
						// No more viewers, stop the stream
						sm.stopStream(streamID)
					}
				}
				sm.streamLock.Unlock()
				toClose = append(toClose, departed{username, streamID})
			}

			delete(sm.userSessions, username)
		}
	}
	sm.userLock.Unlock()

	// Close each departed viewer's live history row (no-op for VOD, which is
	// closed via its own grace path).
	for _, d := range toClose {
		sm.closeLiveHistory(d.username, d.streamID)
	}
}

// userConnections returns every client connection username holds, across all
// active streams, as streamID → client keys. A user's devices may be on
// different streams, so callers must not assume userSession.StreamID is the
// only one. Takes streamLock (userLock may already be held: lock order is
// userLock → streamLock).
func (sm *SessionManager) userConnections(username string) map[string][]string {
	sm.streamLock.RLock()
	defer sm.streamLock.RUnlock()
	conns := map[string][]string{}
	for streamID, buffer := range sm.streamBuffers {
		if !buffer.active {
			continue
		}
		if keys := buffer.userClientKeys(username); len(keys) > 0 {
			conns[streamID] = keys
		}
	}
	return conns
}

// userReading reports whether username reads the catchup buffer of an active
// stream. Takes streamLock (userLock may already be held).
func (sm *SessionManager) userReading(username string) bool {
	sm.streamLock.RLock()
	defer sm.streamLock.RUnlock()
	for _, buffer := range sm.streamBuffers {
		if buffer.active && buffer.hasReader(username) {
			return true
		}
	}
	return false
}

// cleanupUnusedStreams stops streams that have no viewers
func (sm *SessionManager) cleanupUnusedStreams() {
	threshold := time.Now().Add(-sm.streamTimeout)

	sm.streamLock.Lock()
	defer sm.streamLock.Unlock()

	for streamID, session := range sm.streamSessions {
		if session.LastRequested.Before(threshold) && session.Active {
			utils.DebugLog("%s has been inactive for %s, stopping",
				sm.streamLabel(streamID), utils.HumanDuration(time.Since(session.LastRequested)))
			sm.stopStream(streamID)
		}
	}
}

// RegisterUser creates or updates a user session
func (sm *SessionManager) RegisterUser(username, ip, userAgent string) *types.UserSession {
	sm.userLock.Lock()
	defer sm.userLock.Unlock()

	now := time.Now()

	// Check if user already has a session
	if session, exists := sm.userSessions[username]; exists {
		session.LastActive = now
		session.IPAddress = ip
		session.UserAgent = userAgent
		return session
	}

	// Create new session
	session := &types.UserSession{
		Username:   username,
		StartTime:  now,
		LastActive: now,
		IPAddress:  ip,
		UserAgent:  userAgent,
	}

	sm.userSessions[username] = session

	// Try to get Discord info if available
	if sm.db != nil {
		discordID, discordName, err := sm.db.GetDiscordByLDAPUser(username)
		if err == nil {
			session.DiscordID = discordID
			session.DiscordName = discordName
			utils.DebugLog("Linked Discord account %s to user %s", discordName, username)
		}
	}

	utils.InfoLog("New session registered for user %s from %s", username, ip)
	return session
}

// GetUserSession retrieves a user session if it exists
func (sm *SessionManager) GetUserSession(username string) *types.UserSession {
	// Use Lock (not RLock) because we mutate LastActive below.
	sm.userLock.Lock()
	defer sm.userLock.Unlock()

	session, exists := sm.userSessions[username]
	if !exists {
		return nil
	}

	session.LastActive = time.Now()
	return session
}

// RequestStream handles a new stream request and implements connection
// multiplexing: every viewer of streamID shares one upstream connection.
//
// Each call attaches a new client connection and returns its client key, which
// the caller passes to GetClientChannel, GetClientDone and RemoveClient so that
// it only ever reads or releases its own connection. One user may hold several
// connections at once (several devices on one account, often behind the same
// IP); they are independent viewers of the shared upstream.
//
// Channel switch: when the user's previous stream is a different channel that
// nobody else watches (no other user, no other live device of this user), it
// is stopped right away instead of waiting for
// its HTTP handler to notice the client left. Players often open the new
// channel before closing the old one, and providers commonly allow a single
// connection, so the old upstream must be released first. A previous stream
// still watched by someone else is left alone; it ends with its last client.
//
// The server cannot tell one device zapping from a second device of the same
// account (often behind the same IP) opening another channel, so in the latter
// case the first device's channel is released too: with a one-connection
// provider both could not play anyway. Several devices of one account on the
// same channel share it normally.
func (sm *SessionManager) RequestStream(username, streamID, streamType, streamTitle string,
	upstreamURL *url.URL) (*StreamBuffer, string, error) {

	userSession, takeover := sm.enterStream(username, streamID, streamType)

	// Check if this stream is already active
	sm.streamLock.Lock()
	defer sm.streamLock.Unlock()

	client := sm.newStreamClient(username)

	// If this stream already exists, attach the connection as an additional
	// client of the shared upstream.
	if existingBuffer, exists := sm.streamBuffers[streamID]; exists && existingBuffer.active {
		utils.InfoLog("User %s joined existing %s (multiplexed)", username, sm.streamLabel(streamID))

		// A viewer returned — cancel any pending pause-grace stop.
		if sm.cancelPendingStop(streamID) {
			utils.DebugLog("%s resumed before pause grace expired; continuing uninterrupted", sm.streamLabel(streamID))
		}
		// A household viewer back on the stream ends any pause: an old stall
		// must not turn a later stop into one.
		if isHousehold(username) {
			existingBuffer.clearPause()
		}

		joinTitle := streamType
		if streamSession, exists := sm.streamSessions[streamID]; exists {
			streamSession.AddViewer(username)
			streamSession.LastRequested = time.Now()
			joinTitle = streamSession.StreamTitle
		}
		// Record this co-viewer's own history row (multiplexed joiners were
		// previously never recorded). One row per user and stream: a second
		// device of the same user reuses the open row.
		sm.recordLiveHistory(username, streamID, streamType, joinTitle, userSession.IPAddress, userSession.UserAgent)

		// A new connection from this user evicts their connections on this
		// stream that have stopped reading (a reconnect leaving a half-open
		// socket behind): kept, such a client would stall the shared pump for
		// clientStallTimeout. A second device that is actively watching keeps
		// draining its buffer and is left alone.
		existingBuffer.clientsLock.Lock()
		for key, cl := range existingBuffer.clients {
			if cl.user == username && cl.stalled() {
				cl.close()
				delete(existingBuffer.clients, key)
				utils.DebugLog("User %s reconnected to %s; dropped a stalled connection", username, sm.streamLabel(streamID))
			}
		}
		existingBuffer.clients[client.key] = client
		existingBuffer.clientsLock.Unlock()

		return existingBuffer, client.key, nil
	}

	streamBuffer := sm.startStream(username, streamID, streamType, streamTitle, upstreamURL, takeover, client)

	// Record this viewer's history row (opened now, closed when they leave).
	sm.recordLiveHistory(username, streamID, streamType, streamTitle, userSession.IPAddress, userSession.UserAgent)
	return streamBuffer, client.key, nil
}

// StartCatchupRead is BeginCatchupRead for a catchup read that reached the
// end of channel streamID's stopped recording: it starts the channel's live
// stream as RequestStream does (the switch rule, a provider slot or an
// IN_USE refusal, the catchup buffer, which resumes that recording), with
// username as its catchup reader instead of a client, or joins the running
// stream as one. Starting and registering the reader happen under one lock,
// so no "last viewer gone" check can stop the stream in between. A refused
// or failed start stops the stream, and with it the recording again.
func (sm *SessionManager) StartCatchupRead(username, streamID, streamTitle string, upstreamURL *url.URL) (end func(stalled bool)) {
	_, takeover := sm.enterStream(username, streamID, "live")
	sm.streamLock.Lock()
	defer sm.streamLock.Unlock()
	if buffer, exists := sm.streamBuffers[streamID]; exists && buffer.active {
		return sm.addReader(buffer, username)
	}
	buffer := sm.startStream(username, streamID, "live", streamTitle, upstreamURL, takeover, nil)
	return sm.readerEnd(buffer, username)
}

// enterStream records username starting streamID and applies the switch rule
// to their previous stream (see RequestStream). It returns their session and
// whether the start is a takeover (see leavePrevious).
func (sm *SessionManager) enterStream(username, streamID, streamType string) (*types.UserSession, bool) {
	// Get user session, creating if necessary
	var userSession *types.UserSession
	sm.userLock.Lock()
	if session, exists := sm.userSessions[username]; exists {
		userSession = session
	} else {
		userSession = &types.UserSession{
			Username:   username,
			StartTime:  time.Now(),
			LastActive: time.Now(),
		}
		sm.userSessions[username] = userSession
	}

	// Update user session with stream info
	prevStreamID := userSession.StreamID
	userSession.StreamID = streamID
	userSession.StreamType = streamType
	userSession.LastActive = time.Now()
	sm.userLock.Unlock()

	takeover := false
	if prevStreamID != "" && prevStreamID != streamID {
		takeover = sm.leavePrevious(username, prevStreamID)
	}
	return userSession, takeover
}

// startStream creates streamID's stream and starts its upstream pump: with
// client as its first client, or, when client is nil, with username as its
// catchup reader. The caller holds streamLock.
func (sm *SessionManager) startStream(username, streamID, streamType, streamTitle string,
	upstreamURL *url.URL, takeover bool, client *streamClient) *StreamBuffer {
	// Create a new stream session
	streamSession := &types.StreamSession{
		StreamID:      streamID,
		StreamType:    streamType,
		StreamTitle:   streamTitle,
		UpstreamURL:   upstreamURL.String(),
		StartTime:     time.Now(),
		LastRequested: time.Now(),
		Viewers:       make(map[string]time.Time),
		Active:        true,
	}
	sm.streamSessions[streamID] = streamSession

	// Create a new stream buffer with the requesting connection as the first
	// client, or the reader registered before the pump weighs its audience.
	// A reader-only stream shows no slate: nobody would see it. slateOK is
	// fixed here, so a live viewer joining it later gets no slate either.
	streamBuffer := &StreamBuffer{
		streamID:    streamID,
		upstreamURL: upstreamURL.String(),
		active:      true,
		clients:     map[string]*streamClient{},
		stopChan:    make(chan struct{}),
		ready:       make(chan struct{}),
		slateOK:     client != nil && slateEligible(streamType) && !IsFailoverIdentity(username),
		failover: sm.failoverTargets != nil && streamType == "live" &&
			isHousehold(username),
		takeover: takeover,
		readers:  map[string]int{},
	}
	if client != nil {
		streamSession.AddViewer(username)
		streamBuffer.clients[client.key] = client
	} else {
		streamBuffer.readers[username] = 1
	}

	// Start a local disk buffer for live streams when catchup is enabled, unless
	// the provider archives the channel itself: its catchup goes to the provider.
	if sm.catchupManager != nil && sm.catchupManager.IsEnabled() && streamType == "live" {
		id := bareID(path.Base(upstreamURL.Path))
		if !sm.catchupManager.HasUpstreamCatchup(id) {
			if streamBuffer.diskBuffer = sm.catchupManager.StartBuffer(id); streamBuffer.diskBuffer != nil {
				streamBuffer.diskWrite = streamBuffer.diskBuffer.Writer()
			}
		}
	}

	if client != nil && sm.transformFactory != nil {
		streamBuffer.transform = sm.transformFactory(streamID, streamType, func(b []byte) {
			if !streamBuffer.transformOut.Load() {
				streamBuffer.transformOut.Store(true)
			}
			sm.emit(streamBuffer, b)
		})
	}

	sm.streamBuffers[streamID] = streamBuffer

	// Start the single upstream pump that fans out to all clients
	go sm.streamToClients(streamBuffer, upstreamURL)

	utils.InfoLog("Started new %s for user %s", sm.streamLabel(streamID), username)
	return streamBuffer
}

// leavePrevious applies the switch rule (see RequestStream) to username's
// previous stream prevStreamID: stopped when nobody else watches it, else
// left to its other viewers. It reports whether the next start is a takeover,
// i.e. waits up to slotWait for the slot the previous stream frees: it held
// one (a live buffer, or a VOD view, whose download keeps it a moment).
func (sm *SessionManager) leavePrevious(username, prevStreamID string) (takeover bool) {
	sm.streamLock.Lock()
	prevBuffer, hasBuffer := sm.streamBuffers[prevStreamID]
	// Leave a previous stream alone while someone else still watches it:
	// another user, or another device of this user (a second live
	// connection besides the one switching away). Stalled connections (a
	// reconnect's half-open socket) don't count.
	if hasBuffer && prevBuffer.active && prevBuffer.watchedBeyond(username, true) {
		// Kept only for guests: still wait for the slot, which the new
		// stream takes once this viewer's old connection leaves and the
		// previous stream drops to Share class.
		takeover = prevBuffer.ownSlot.Load() && !prevBuffer.watchedBeyond(username, false)
		sm.streamLock.Unlock()
		return takeover
	}
	vodLeft := false
	if hasBuffer && prevBuffer.active {
		takeover = prevBuffer.ownSlot.Load()
		sm.stopStream(prevStreamID)
	}
	// A previous stream without a live buffer (e.g. a VOD view) still
	// lists this user as a viewer: release that too.
	if prevStream, ok := sm.streamSessions[prevStreamID]; ok {
		prevStream.RemoveViewer(username)
		if !hasBuffer && prevStream.StreamType != "live" {
			takeover, vodLeft = true, true
		}
	}
	hook := sm.vodLeft
	sm.streamLock.Unlock()
	if vodLeft && hook != nil {
		hook(prevStreamID)
	}
	// Close the departing viewer's history row for the previous stream.
	sm.closeLiveHistory(username, prevStreamID)
	return takeover
}

// LeavePreviousStream applies RequestStream's switch rule for username
// starting streamID outside RequestStream (a movie or series), so their own
// previous stream never makes it "in use". It reports a takeover: the start
// should wait up to SlotWait for the slot the previous stream frees.
func (sm *SessionManager) LeavePreviousStream(username, streamID string) (takeover bool) {
	sm.userLock.Lock()
	prev := ""
	if us, ok := sm.userSessions[username]; ok {
		prev = us.StreamID
	}
	sm.userLock.Unlock()
	return prev != "" && prev != streamID && sm.leavePrevious(username, prev)
}

// SlotWait is how long a takeover waits for the slot its viewer's previous
// stream frees.
func (sm *SessionManager) SlotWait() time.Duration {
	return sm.slotWait
}

// SetVODLeftHook sets fn, called with a VOD view's stream ID when its viewer
// switched away, so the server lets that download's slot go at once.
func (sm *SessionManager) SetVODLeftHook(fn func(streamID string)) {
	sm.streamLock.Lock()
	sm.vodLeft = fn
	sm.streamLock.Unlock()
}

// CatchupIdleLimit is how long a catchup read may wait on one write before it
// ends as a pause: the pause grace, since players read ahead from the disk
// buffer and then idle for long stretches. 0 (pause handling off): no limit.
func (sm *SessionManager) CatchupIdleLimit() time.Duration {
	sm.streamLock.RLock()
	defer sm.streamLock.RUnlock()
	return sm.pauseGrace
}

// newStreamClient allocates a connection for username with a unique client
// key, its jitter buffer and done signal.
func (sm *SessionManager) newStreamClient(username string) *streamClient {
	return &streamClient{
		ch:   make(chan []byte, clientBufferChunks),
		done: make(chan struct{}),
		key:  fmt.Sprintf("%s#%d", username, sm.clientSeq.Add(1)),
		user: username,
	}
}

// stalled reports whether the client has stopped reading: its whole jitter
// buffer is queued up. A live viewer keeps it near empty.
func (cl *streamClient) stalled() bool {
	return len(cl.ch) == cap(cl.ch)
}

// userClientKeys returns the keys of username's clients on this buffer.
// ShareIdentityPrefix starts the internal username of a share link's viewers
// ("share:<token prefix>"). A share has its own identity rather than its
// creator's, so a guest's stream never counts as one of the creator's devices
// (which would let either stop the other's channel on a switch).
const ShareIdentityPrefix = "share:"

// isHousehold reports whether user is a household viewer: not a share link's
// guest nor a forwarded (failover) client.
func isHousehold(user string) bool {
	return !IsShareIdentity(user) && !IsFailoverIdentity(user)
}

// IsShareIdentity reports whether username is a share link's identity.
func IsShareIdentity(username string) bool {
	return strings.HasPrefix(username, ShareIdentityPrefix)
}

// audienceClass is the provider-slot priority of this stream: Foreground while
// any household client watches, a catchup reader reads or a household viewer
// paused it, Share while only guests (share-link or forwarded clients) do,
// Background when nobody does.
func (b *StreamBuffer) audienceClass() provider.Class {
	if b.protected() {
		return provider.Foreground
	}
	b.clientsLock.RLock()
	defer b.clientsLock.RUnlock()
	class := provider.Background
	for _, cl := range b.clients {
		if isHousehold(cl.user) {
			return provider.Foreground
		}
		class = provider.Share
	}
	return class
}

func (b *StreamBuffer) userClientKeys(username string) []string {
	b.clientsLock.RLock()
	defer b.clientsLock.RUnlock()
	return b.userClientKeysLocked(username)
}

// userClientKeysLocked is userClientKeys for callers holding clientsLock.
func (b *StreamBuffer) userClientKeysLocked(username string) []string {
	var keys []string
	for key, cl := range b.clients {
		if cl.user == username {
			keys = append(keys, key)
		}
	}
	return keys
}

// watchedBeyond reports whether this buffer is still watched once username's
// switching device leaves it: another user has a client, or username has at
// least two live (non-stalled) connections, i.e. another device of theirs stays.
// Another user reading its catchup buffer counts too.
// Guest clients (share-link, forwarded) count only when guests is true.
func (b *StreamBuffer) watchedBeyond(username string, guests bool) bool {
	if b.hasReaderOtherThan(username) {
		return true
	}
	b.clientsLock.RLock()
	defer b.clientsLock.RUnlock()
	live := 0
	for _, cl := range b.clients {
		if !guests && !isHousehold(cl.user) {
			continue
		}
		if cl.user != username {
			return true
		}
		if !cl.stalled() {
			live++
		}
	}
	return live >= 2
}

// deliver enqueues a chunk for one client, applying back-pressure.
//
// A client with room (or one already gone) is served without a timer. Once its
// buffer is full: on a stream with a disk buffer and a pause grace, any client
// still full after pauseStallTimeout is closed, so a pause never stops the
// recording. Otherwise,
// when sole is true (the only viewer) it blocks until the client accepts the
// chunk or disconnects — reproducing a direct connection's TCP back-pressure;
// with multiple viewers a client whose buffer stays full past
// clientStallTimeout is dropped so it cannot freeze the shared upstream for
// everyone else. Returns true if the client was closed.
func (sm *SessionManager) deliver(buffer *StreamBuffer, cl *streamClient, chunk []byte, sole bool) (dropped bool) {
	select {
	case cl.ch <- chunk:
		return false
	case <-cl.done:
		return false
	default:
	}
	pausable := buffer.diskBuffer != nil && sm.pauseGrace > 0
	if sole && !pausable {
		select {
		case cl.ch <- chunk:
		case <-cl.done:
		case <-buffer.stopChan:
		}
		return false
	}
	timeout := sm.clientStallTimeout
	if pausable {
		timeout = sm.pauseStallTimeout
	}
	stall := time.NewTimer(timeout)
	defer stall.Stop()
	select {
	case cl.ch <- chunk:
		return false
	case <-cl.done:
		return false
	case <-buffer.stopChan:
		return false
	case <-stall.C:
		cl.close()
		return true
	}
}

// reconnectAttempts bounds the redials of a protected stream's upstream.
const reconnectAttempts = 3

// streamToClients pumps the single upstream connection and fans each chunk out
// to every attached client. It is the only reader of the upstream body.
func (sm *SessionManager) streamToClients(buffer *StreamBuffer, upstreamURL *url.URL) {
	utils.DebugLog("Starting stream from %s", utils.MaskURL(upstreamURL.String()))
	if buffer.transform != nil {
		defer buffer.transform.Close()
	}

	// Create a context that cancels when the stream is stopped
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-buffer.stopChan
		cancel()
	}()

	// Hold a provider slot for the life of the stream. It is in the
	// foreground while the household watches (Share while only share-link
	// viewers do, so the household can take it back), so a background VOD
	// download holding
	// the provider's only connection is paused to make room. If the slot is
	// taken back for another watched stream (the provider cannot serve both),
	// this stream stops; its players reconnect if they still want it.
	// A live start never takes a slot from a same-class holder (see
	// acquirePolite). A failover stream tries the own provider politely,
	// then the fallback instances (see failoverAttempt).
	// lease is reassigned when a slate retry gets a new one.
	var lease *provider.Lease
	defer func() {
		buffer.ownSlot.Store(false)
		lease.Release()
	}()
	var resp *http.Response
	var uerr *UpstreamError
	// redial dials the upstream again after a start failure (slate retry) or
	// a protected stream's drop (reconnect), keeping the held slot. A failover
	// stream starts over: a slow own provider can still recover (no own
	// timeout), so the slot it may hold goes back first.
	redial := func() (*http.Response, *UpstreamError) { return sm.dialUpstream(ctx, upstreamURL) }
	if buffer.failover {
		start := func(ownTimeout time.Duration) (*http.Response, *UpstreamError) {
			buffer.ownSlot.Store(false)
			lease.Release()
			r, l, err := sm.failoverAttempt(ctx, buffer, upstreamURL, ownTimeout)
			lease = l
			return r, err
		}
		redial = func() (*http.Response, *UpstreamError) { return start(0) }
		resp, uerr = start(sm.failoverOwnTimeout)
	} else {
		var slotErr *UpstreamError
		lease, slotErr = sm.acquirePolite(ctx, buffer)
		if slotErr != nil {
			buffer.markReady(slotErr)
			sm.stopStreamLocking(buffer)
			return
		}
		buffer.ownSlot.Store(true)
		sm.watchPreemption(ctx, buffer, lease)

		// Dial the upstream. dialUpstream sets the same headers as before: never
		// inject Range, so the upstream returns a natural 200 with Content-Length
		// rather than a 206 that may lack a Content-Range total (which causes
		// avformat errors in media players). 200 and 206 are both accepted, since
		// some providers return 206 unconditionally.
		resp, uerr = redial()
	}

	// Raise slating before Ready so whoever wakes on Ready already sees it.
	slating := uerr != nil && sm.slateEnabled(buffer)
	buffer.slating.Store(slating)
	if slating {
		buffer.noteOwnErr(uerr)
	}

	// Release the HTTP handler waiting to learn whether this stream came up, so
	// it can choose a response before committing to a 200.
	buffer.markReady(uerr)

	if uerr != nil {
		utils.ErrorLog("Upstream failed for %s: %s", sm.streamLabel(buffer.streamID), utils.ErrForLog(uerr))

		if !slating {
			sm.stopStreamLocking(buffer)
			return
		}
		// Show the viewer what went wrong and keep retrying the provider. This
		// returns a live response only if the upstream came back.
		resp = sm.serveSlateAndRetry(ctx, buffer, redial, uerr)
		buffer.slating.Store(false)
		if resp != nil && !buffer.failover {
			buffer.noteOwnErr(nil) // failover streams were noted by failoverAttempt
		}
		if resp == nil {
			sm.stopStreamLocking(buffer)
			return
		}
	}

	// resp is reassigned when a slate retry succeeds, so close whatever is
	// current at return rather than capturing the original.
	defer func() {
		if resp != nil {
			_ = resp.Body.Close()
		}
	}()

	// The buffer was created active; the pump does not flip the flag itself so
	// that every read/write of buffer.active stays under sm.streamLock.
	dataBuffer := make([]byte, streamChunkSize)

	// LastRequested only needs to stay fresh relative to streamTimeout (minutes),
	// so throttle the streamLock update rather than taking the lock per chunk.
	var lastTouch time.Time

	for {
		// Stop requested
		select {
		case <-buffer.stopChan:
			utils.DebugLog("%s stopped", sm.streamLabel(buffer.streamID))
			return
		default:
		}

		n, rerr := resp.Body.Read(dataBuffer)
		if n > 0 {
			// Each client reads concurrently, so the chunk must be its own copy
			// (dataBuffer is reused on the next read).
			chunk := make([]byte, n)
			copy(chunk, dataBuffer[:n])
			switch t := buffer.transform; {
			case t == nil:
				sm.emit(buffer, chunk)
			case !buffer.gaveUp && t.Write(chunk):
				// transformed: the transform emits its own output
			default:
				if !buffer.gaveUp { // given up: raw from here, its clock jumps once if it had output
					buffer.gaveUp = true
					if buffer.transformOut.Load() {
						buffer.rawMarker = tsutil.NewMarker()
					}
				}
				sm.emit(buffer, buffer.rawMarker.Mark(chunk)) // nil marker: unchanged
			}

			// Touch stream LastRequested to avoid cleanup timeout while data flows.
			if now := time.Now(); now.Sub(lastTouch) >= time.Second {
				lastTouch = now
				sm.streamLock.Lock()
				if ss, ok := sm.streamSessions[buffer.streamID]; ok {
					ss.LastRequested = now
				}
				sm.streamLock.Unlock()
			}
		}
		if rerr != nil {
			if rerr != io.EOF && ctx.Err() == nil {
				sm.streamLock.RLock()
				ss := sm.streamSessions[buffer.streamID]
				sm.streamLock.RUnlock()
				var via string
				if ss != nil {
					via, _ = ss.GetVia()
				}
				if via != "" {
					// rerr names the fallback's address: log its name only.
					utils.ErrorLog("Error reading from upstream: %s via %s", sm.streamLabel(buffer.streamID), via)
				} else {
					utils.ErrorLog("Error reading from upstream: %v", rerr)
				}
			}
			// The dead connection must not count against the provider's
			// limit during the backoff.
			_ = resp.Body.Close()
			if resp = sm.reconnect(ctx, buffer, redial); resp != nil {
				continue
			}
			sm.stopStreamLocking(buffer)
			return
		}
	}
}

// emit sends one chunk to the stream's clients, disk buffer and probe taps.
func (sm *SessionManager) emit(buffer *StreamBuffer, chunk []byte) {
	buffer.emitMu.Lock()
	defer buffer.emitMu.Unlock()
	sm.fanOut(buffer, chunk)

	// Async disk write for local catchup (non-blocking, never stalls the pump)
	if buffer.diskWrite != nil {
		buffer.diskWrite(chunk)
	}

	// Feed any attached probe taps (e.g. technical-info sampling). Almost
	// always empty, so this is a cheap lock+iterate over nothing.
	buffer.probeTapsLock.Lock()
	taps := buffer.probeTaps
	buffer.probeTapsLock.Unlock()
	for _, t := range taps {
		t.feed(chunk)
	}
}

// reconnect redials the upstream of a stream that ended while a paused viewer
// or a catchup reader protects it, so its recording goes on in the same disk
// buffer (the readers would otherwise lose it). It returns nil, and the
// stream stops, when it is unprotected, stopping, or every attempt failed.
func (sm *SessionManager) reconnect(ctx context.Context, buffer *StreamBuffer, redial func() (*http.Response, *UpstreamError)) *http.Response {
	backoff := sm.reconnectBackoff
	for attempt := 1; attempt <= reconnectAttempts; attempt++ {
		if sm.stopRequested(ctx, buffer) || !buffer.protected() {
			return nil
		}
		t := time.NewTimer(backoff)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil
		}
		backoff *= 2
		utils.InfoLog("Upstream ended for %s; reconnecting (attempt %d/%d)", sm.streamLabel(buffer.streamID), attempt, reconnectAttempts)
		resp, uerr := redial()
		if uerr == nil {
			return resp
		}
		utils.WarnLog("Reconnect of %s failed: %s", sm.streamLabel(buffer.streamID), sm.failoverReason(uerr))
	}
	return nil
}

// watchPreemption stops the stream when the arbiter wants lease back for
// another watched stream, until ctx ends or stop is called.
func (sm *SessionManager) watchPreemption(ctx context.Context, buffer *StreamBuffer, lease *provider.Lease) (stop func()) {
	done := make(chan struct{})
	go func() {
		select {
		case <-lease.Preempted():
			utils.WarnLog("Provider slot: %s gives its connection to another watched stream", sm.streamLabel(buffer.streamID))
			sm.stopStreamLocking(buffer)
		case <-ctx.Done():
		case <-done:
		}
	}()
	return func() { close(done) }
}

// fanOut delivers one chunk to every attached client in parallel and waits for
// all of them to accept it (or be dropped) before returning. This is what gives
// the pump its back-pressure: it cannot read the next upstream chunk until the
// slowest healthy client has taken the current one.
func (sm *SessionManager) fanOut(buffer *StreamBuffer, chunk []byte) {
	buffer.clientsLock.RLock()
	targets := make([]*streamClient, 0, len(buffer.clients))
	for _, cl := range buffer.clients {
		targets = append(targets, cl)
	}
	buffer.clientsLock.RUnlock()

	// drop delivers chunk to cl and removes cl if it stalled. A stalled sole
	// client (paused on a recorded stream) is removed here too: a paused
	// player may keep its socket open, leaving its handler blocked in Write,
	// and the stream must be marked paused now. The handler's later
	// RemoveClient is a no-op.
	drop := func(cl *streamClient, sole bool) {
		if !sm.deliver(buffer, cl, chunk, sole) {
			return
		}
		if sole {
			utils.DebugLog("Closed stalled client %s of %s (paused?)", cl.user, sm.streamLabel(buffer.streamID))
		} else {
			utils.WarnLog("Dropping slow client %s from %s (buffer stalled)", cl.user, sm.streamLabel(buffer.streamID))
		}
		sm.RemoveClient(buffer.streamID, cl.user, cl.key)
	}

	switch len(targets) {
	case 0:
		return
	case 1:
		// Sole viewer: deliver inline on the pump goroutine (no fan-out
		// goroutine or WaitGroup).
		drop(targets[0], true)
		return
	}

	var wg sync.WaitGroup
	wg.Add(len(targets))
	for _, cl := range targets {
		go func(cl *streamClient) {
			defer wg.Done()
			drop(cl, false)
		}(cl)
	}
	wg.Wait()
}

// GetClientChannel retrieves the data channel of the client connection
// identified by clientKey (as returned by RequestStream).
func (sm *SessionManager) GetClientChannel(streamID, clientKey string) (chan []byte, bool) {
	sm.streamLock.RLock()
	defer sm.streamLock.RUnlock()

	buffer, exists := sm.streamBuffers[streamID]
	if !exists || !buffer.active {
		return nil, false
	}

	buffer.clientsLock.RLock()
	defer buffer.clientsLock.RUnlock()

	cl, exists := buffer.clients[clientKey]
	if !exists {
		return nil, false
	}
	return cl.ch, true
}

// GetClientDone returns the termination signal for a specific client. The HTTP
// handler selects on it so it exits when the pump drops the client (slow viewer)
// or the stream stops.
func (sm *SessionManager) GetClientDone(streamID, clientKey string) (<-chan struct{}, bool) {
	sm.streamLock.RLock()
	defer sm.streamLock.RUnlock()

	buffer, exists := sm.streamBuffers[streamID]
	if !exists || !buffer.active {
		return nil, false
	}

	buffer.clientsLock.RLock()
	defer buffer.clientsLock.RUnlock()

	cl, exists := buffer.clients[clientKey]
	if !exists {
		return nil, false
	}
	return cl.done, true
}

// RemoveClient detaches username's client connection identified by clientKey
// (as returned by RequestStream) from a stream. Its user stays a viewer, and keeps
// their history row, while they still have another connection on the stream
// (e.g. a second device); the stream stops once its last client is gone.
//
// Deliberately does NOT clear userSession.StreamID/StreamType here: a closed
// HTTP connection looks identical whether the user is switching channels or
// "pausing" (TiviMate disconnects, then resumes later via timeshift). Leaving
// the previous stream ID in place lets RequestStream's switch-detection work
// correctly regardless of request ordering — it overwrites StreamID when the
// user starts a genuinely different stream, and converts any pending
// pause-grace stop on the old stream into an immediate one. Idle sessions are
// fully reaped by cleanupExpiredSessions/DisconnectUser regardless.
func (sm *SessionManager) RemoveClient(streamID, username, clientKey string) {
	sm.streamLock.Lock()

	// Signal the client's HTTP handler to finish, then detach it.
	buffer, exists := sm.streamBuffers[streamID]
	if !exists {
		sm.streamLock.Unlock()
		return
	}

	buffer.clientsLock.Lock()
	cl, removed := buffer.clients[clientKey]
	if removed {
		// Leaving with a full buffer (stall timeout, or TiviMate closing
		// while paused) is a stall; a guest's never protects the stream.
		if cl.stalled() {
			buffer.noteStall(cl.user)
		}
		cl.close()
		delete(buffer.clients, clientKey)
	}
	// When the client is already gone (the stream stopped, which detaches
	// every client), the user's viewer entry and history row are still
	// released below.
	userStillWatching := len(buffer.userClientKeysLocked(username)) > 0
	buffer.clientsLock.Unlock()

	if userStillWatching {
		sm.streamLock.Unlock()
		utils.DebugLog("User %s closed one of their connections to %s; another is still watching", username, sm.streamLabel(streamID))
		return
	}

	// Capture the history ID under the lock (liveHistoryMu only, no DB I/O).
	// The DB row is closed after releasing streamLock so a synchronous DB write
	// never blocks the global stream map.
	historyID := sm.captureLiveHistoryID(username, streamID)

	// A handler's call after the pump already removed its stalled client
	// changes nothing worth logging.
	left := removed
	if streamSession, exists := sm.streamSessions[streamID]; exists {
		left = left || streamSession.HasViewer(username)
		streamSession.RemoveViewer(username)
	}
	sm.lastViewerGone(buffer, username)

	sm.streamLock.Unlock()
	sm.closeHistoryRow(historyID)
	if left {
		utils.InfoLog("User %s removed from %s", username, sm.streamLabel(streamID))
	}
}

// lastViewerGone decides what happens to buffer once username, its last client
// or catchup reader, left it: nothing while a client or reader remains or
// once the stream stopped.
// Catchup-enabled live streams get a grace window before stopping for real, so
// a TiviMate "pause" (which looks like a disconnect to us) followed by a resume
// keeps recording with no gap. A genuine channel switch is detected and stopped
// immediately in RequestStream instead. A lent stream stops at once so its slot
// frees for the next request. When a household client stalled within the last
// pause grace, the stream is marked paused and keeps its slot (Foreground)
// during the grace. The caller must hold streamLock.
func (sm *SessionManager) lastViewerGone(buffer *StreamBuffer, username string) {
	buffer.clientsLock.RLock()
	clients := len(buffer.clients)
	buffer.clientsLock.RUnlock()
	if !buffer.active || clients > 0 || buffer.hasReaders() {
		return
	}
	if buffer.diskBuffer != nil && sm.pauseGrace > 0 && !IsFailoverIdentity(username) {
		if at := buffer.lastStallAt.Load(); at != 0 && time.Since(time.Unix(0, at)) < sm.pauseGrace {
			buffer.paused.Store(true)
		}
		sm.schedulePendingStop(buffer.streamID)
	} else {
		sm.stopStream(buffer.streamID)
	}
}

// stopStreamLocking acquires streamLock and stops buffer's stream, unless a
// newer stream of the channel replaced it (a stopped stream's pump winding
// down must not stop its successor). Used by the upstream pump goroutine,
// which does not otherwise hold the lock.
func (sm *SessionManager) stopStreamLocking(buffer *StreamBuffer) {
	sm.streamLock.Lock()
	defer sm.streamLock.Unlock()
	if sm.streamBuffers[buffer.streamID] == buffer {
		sm.stopStream(buffer.streamID)
	}
}

// schedulePendingStop delays stopping streamID by sm.pauseGrace instead of
// stopping it immediately, keeping the upstream pump (and catchup recording)
// alive in case the viewer resumes — e.g. TiviMate "pauses" by disconnecting
// and later resumes via a timeshift request. The caller must hold streamLock.
func (sm *SessionManager) schedulePendingStop(streamID string) {
	if _, exists := sm.pendingStops[streamID]; exists {
		return
	}
	cancel := make(chan struct{})
	sm.pendingStops[streamID] = cancel
	utils.DebugLog("%s has no viewers; keeping it alive for up to %s in case of resume (pause/timeshift)",
		sm.streamLabel(streamID), utils.HumanDuration(sm.pauseGrace))

	go func() {
		select {
		case <-time.After(sm.pauseGrace):
		case <-cancel:
			return
		}
		sm.streamLock.Lock()
		defer sm.streamLock.Unlock()
		if current, ok := sm.pendingStops[streamID]; ok && current == cancel {
			delete(sm.pendingStops, streamID)
			utils.DebugLog("%s pause grace expired with no viewers returning; stopping", sm.streamLabel(streamID))
			sm.stopStream(streamID)
		}
	}()
}

// cancelPendingStop cancels a scheduled stop for streamID, if any (silently —
// callers that represent a genuine "viewer returned" event should log that
// themselves; this is also called from stopStream itself, where logging
// "resumed" would be misleading). A cancelled stop clears the stream's pause.
// The caller must hold streamLock.
func (sm *SessionManager) cancelPendingStop(streamID string) bool {
	if cancel, ok := sm.pendingStops[streamID]; ok {
		close(cancel)
		delete(sm.pendingStops, streamID)
		if b := sm.streamBuffers[streamID]; b != nil {
			b.clearPause()
		}
		return true
	}
	return false
}

// ReleasePausedStream stops the live stream of channel id (with or without an
// extension) when it has no viewers and is only kept for the pause grace. A
// viewer who left it for catchup the buffer cannot serve needs the provider
// connection it holds. It reports whether a stream was stopped.
func (sm *SessionManager) ReleasePausedStream(id string) bool {
	bare := bareID(id)
	sm.streamLock.Lock()
	defer sm.streamLock.Unlock()
	for streamID := range sm.pendingStops {
		if bareID(streamID) == bare {
			utils.InfoLog("Catchup: closing paused %s to free the provider connection", sm.streamLabel(streamID))
			sm.stopStream(streamID) // also cancels the pending stop
			return true
		}
	}
	return false
}

// BeginCatchupRead records username reading the catchup buffer of channel id
// (with or without an extension): while the read lasts the live stream counts
// as watched, so it keeps its provider slot and is not stopped. It cancels a
// pending pause-grace stop. The returned end (idempotent) ends the read; it is
// a no-op when no live stream of the channel runs. stalled tells that the read
// ended because the client stopped taking data: a household reader's pause.
func (sm *SessionManager) BeginCatchupRead(username, id string) (end func(stalled bool)) {
	bare := bareID(id)
	sm.streamLock.Lock()
	defer sm.streamLock.Unlock()
	var buffer *StreamBuffer
	for streamID, b := range sm.streamBuffers {
		if b.active && b.diskBuffer != nil && bareID(streamID) == bare {
			buffer = b
			break
		}
	}
	if buffer == nil {
		return func(bool) {}
	}
	return sm.addReader(buffer, username)
}

// addReader registers username as a catchup reader of the active buffer,
// cancelling a pending pause-grace stop, and returns its end. The caller
// holds streamLock.
func (sm *SessionManager) addReader(buffer *StreamBuffer, username string) (end func(stalled bool)) {
	if sm.cancelPendingStop(buffer.streamID) {
		utils.DebugLog("%s resumed via catchup before pause grace expired; continuing uninterrupted", sm.streamLabel(buffer.streamID))
	}
	buffer.readersMu.Lock()
	buffer.readers[username]++
	buffer.readersMu.Unlock()
	return sm.readerEnd(buffer, username)
}

// readerEnd returns the idempotent end of username's catchup read of buffer
// (see BeginCatchupRead).
func (sm *SessionManager) readerEnd(buffer *StreamBuffer, username string) (end func(stalled bool)) {
	var once sync.Once
	return func(stalled bool) {
		once.Do(func() {
			if stalled {
				buffer.noteStall(username)
			}
			sm.streamLock.Lock()
			defer sm.streamLock.Unlock()
			buffer.readersMu.Lock()
			if n := buffer.readers[username]; n <= 1 {
				delete(buffer.readers, username) // never creates an entry
			} else {
				buffer.readers[username] = n - 1
			}
			buffer.readersMu.Unlock()
			if buffer.active && sm.streamBuffers[buffer.streamID] == buffer {
				sm.lastViewerGone(buffer, username)
			}
		})
	}
}

// stopStream stops an active stream and disconnects all of its clients.
// The caller must hold sm.streamLock.
func (sm *SessionManager) stopStream(streamID string) {
	// Cancel any scheduled pause-grace stop — we're stopping for real now
	// (e.g. the viewer switched to a different channel).
	sm.cancelPendingStop(streamID)

	utils.DebugLog("Stopping %s", sm.streamLabel(streamID))

	buffer, exists := sm.streamBuffers[streamID]
	if !exists || !buffer.active {
		return
	}

	// Signal the upstream pump to stop (Once prevents double-close panic)
	buffer.stopOnce.Do(func() { close(buffer.stopChan) })
	buffer.active = false
	buffer.paused.Store(false)

	// Release any handler still waiting to learn whether this stream came up.
	// Normally the pump has already marked it ready and this is a no-op; it only
	// matters when a stream is torn down before the upstream dial finished, where
	// otherwise the handler would block until its own timeout.
	buffer.markReady(&UpstreamError{Key: KeyUnreachable})

	// Signal every client's HTTP handler to finish
	buffer.clientsLock.Lock()
	for _, cl := range buffer.clients {
		cl.close()
	}
	buffer.clients = make(map[string]*streamClient)
	buffer.clientsLock.Unlock()

	// Stop disk buffer with grace period so in-flight timeshift readers can finish.
	// TiviMate closes the live connection BEFORE opening timeshift, so we must keep
	// the file alive briefly. Catchup reads hold the files past the grace
	// (catchup.Manager.Hold).
	if buffer.diskBuffer != nil && sm.catchupManager != nil {
		sm.catchupManager.StopBuffer(buffer.diskBuffer.StreamID())
	}

	// Update the stream session
	if streamSession, exists := sm.streamSessions[streamID]; exists {
		streamSession.Active = false
	}

	utils.DebugLog("%s stopped and all clients disconnected", sm.streamLabel(streamID))
}

// GetAllSessions returns all current user sessions
func (sm *SessionManager) GetAllSessions() []*types.UserSession {
	sm.userLock.RLock()
	defer sm.userLock.RUnlock()

	sessions := make([]*types.UserSession, 0, len(sm.userSessions))
	for _, session := range sm.userSessions {
		sessions = append(sessions, session)
	}

	return sessions
}

// GetAllStreams returns all active stream sessions
func (sm *SessionManager) GetAllStreams() []*types.StreamSession {
	sm.streamLock.RLock()
	defer sm.streamLock.RUnlock()

	streams := make([]*types.StreamSession, 0, len(sm.streamSessions))
	for _, stream := range sm.streamSessions {
		if stream.Active {
			streams = append(streams, stream)
		}
	}

	return streams
}

// DisconnectUser forcibly disconnects all streams for a user
func (sm *SessionManager) DisconnectUser(username string) {
	sm.userLock.Lock()
	userSession, exists := sm.userSessions[username]
	if !exists {
		sm.userLock.Unlock()
		return
	}

	userSession.StreamID = ""
	userSession.StreamType = ""
	sm.userLock.Unlock()

	// Remove every connection the user holds, on every stream: their devices
	// may be watching different channels.
	for streamID, keys := range sm.userConnections(username) {
		for _, key := range keys {
			sm.RemoveClient(streamID, username, key)
		}
	}

	utils.InfoLog("User %s forcibly disconnected", username)
}

// GetStreamInfo gets information about a specific stream
func (sm *SessionManager) GetStreamInfo(streamID string) (*types.StreamSession, bool) {
	sm.streamLock.RLock()
	defer sm.streamLock.RUnlock()

	session, exists := sm.streamSessions[streamID]
	return session, exists
}

// CaptureStreamSample returns up to maxBytes of upstream data for an actively
// buffered (multiplexed live) stream, sampled from bytes already flowing
// through its existing pump — it does NOT open any additional connection to
// the provider. Returns an error if the stream has no active shared buffer
// (e.g. it is a VOD view, which has no persistent upstream connection to tap).
// If the timeout elapses before maxBytes is reached, whatever was captured so
// far is returned (which may be a usable, if smaller, sample).
func (sm *SessionManager) CaptureStreamSample(streamID string, maxBytes int, timeout time.Duration) ([]byte, error) {
	sm.streamLock.RLock()
	buffer, exists := sm.streamBuffers[streamID]
	sm.streamLock.RUnlock()
	if !exists || !buffer.active {
		return nil, fmt.Errorf("no active shared upstream connection for stream %s", streamID)
	}

	tap := newProbeTap(maxBytes)
	buffer.probeTapsLock.Lock()
	buffer.probeTaps = append(buffer.probeTaps, tap)
	buffer.probeTapsLock.Unlock()
	defer func() {
		buffer.probeTapsLock.Lock()
		for i, t := range buffer.probeTaps {
			if t == tap {
				buffer.probeTaps = append(buffer.probeTaps[:i], buffer.probeTaps[i+1:]...)
				break
			}
		}
		buffer.probeTapsLock.Unlock()
	}()

	select {
	case <-tap.done:
		return tap.snapshot(), nil
	case <-time.After(timeout):
		if sample := tap.snapshot(); len(sample) > 0 {
			return sample, nil
		}
		return nil, fmt.Errorf("timed out sampling stream %s", streamID)
	}
}

// SetSessionTimeout sets the user session timeout duration
func (sm *SessionManager) SetSessionTimeout(timeout time.Duration) {
	sm.sessionTimeout = timeout
}

// SetStreamTimeout sets the unused stream timeout duration
func (sm *SessionManager) SetStreamTimeout(timeout time.Duration) {
	sm.streamTimeout = timeout
}

// SetPauseGrace sets how long a catchup-enabled live stream stays alive
// (upstream connection open, disk recording continuing) after its last
// viewer disconnects, so a pause/resume via timeshift has no recording gap.
// 0 disables the behavior.
func (sm *SessionManager) SetPauseGrace(d time.Duration) {
	sm.pauseGrace = d
}

// SetTempLinkTimeout sets the temporary link expiration duration
func (sm *SessionManager) SetTempLinkTimeout(timeout time.Duration) {
	sm.tempLinkTimeout = timeout
}

// SetVODCacheStaleAge sets how long a cached file can go unaccessed before cleanup.
func (sm *SessionManager) SetVODCacheStaleAge(d time.Duration) {
	sm.vodCacheStaleAge = d
}

// SetClientStallTimeout sets how long the pump waits on a multiplexed client
// whose buffer is full before dropping it (to protect the other viewers).
func (sm *SessionManager) SetClientStallTimeout(d time.Duration) {
	if d > 0 {
		sm.clientStallTimeout = d
	}
}

// SetPauseStallTimeout sets how long the pump waits on any client of a stream
// recorded to a disk buffer whose buffer is full before closing it.
func (sm *SessionManager) SetPauseStallTimeout(d time.Duration) {
	if d > 0 {
		sm.pauseStallTimeout = d
	}
}

// SetSlateCache configures pruning of the on-disk slate clip cache: clips not
// modified within age are deleted (they are regenerated on demand). An empty dir
// or a non-positive age disables pruning.
func (sm *SessionManager) SetSlateCache(dir string, age time.Duration) {
	sm.slateCacheDir = dir
	sm.slateStaleAge = age
}
