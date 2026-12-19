/*
 * stream-share is a project to efficiently share the use of an IPTV service.
 * Copyright (C) 2025  Lucas Duport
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

package catchup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lucasduport/stream-share/pkg/tsutil"
	"github.com/lucasduport/stream-share/pkg/utils"
)

const (
	indexSampleInterval = 1 << 20 // sample every 1 MB
	writeChanCap        = 2048    // ~256 MB slack at 128 KB chunks before drops
)

// rotationGracePeriod is how long an evicted file stays for readers (a var for tests).
var rotationGracePeriod = 60 * time.Second

type indexEntry struct {
	wallTime   time.Time
	byteOffset int64
}

// segment holds the metadata for one on-disk buffer file.
type segment struct {
	filePath  string
	startTime time.Time
	index     []indexEntry
	total     int64 // bytes written to this file
}

// DiskBuffer writes an append-only MPEG-TS file and maintains a time→offset index.
// All disk writes happen in a dedicated goroutine so callers are never blocked.
//
// When maxBytes > 0 and the current file reaches that size it is rotated: current
// becomes prev (still seekable), a new file is opened, and the file that was in prev
// is deleted after rotationGracePeriod so in-flight readers can finish. Two files
// (≤ 2×maxBytes) cover a full window of history; on disk that is up to 3×maxBytes
// while rotation is failing, plus an evicted file during its grace period.
type DiskBuffer struct {
	streamID string
	maxBytes int64 // 0 = unlimited

	// writeCh and drainDone are replaced by Restart: writeCh under sendMu,
	// drainDone under sendMu and indexMu.
	writeCh   chan []byte   // pump goroutine sends slices here
	drainDone chan struct{} // closed by drainLoop when all writes are flushed to disk
	stopped   int32         // accessed via atomic
	sendMu    sync.Mutex    // orders Write's send before Stop's close
	// rotateFailing is set while the next file cannot be created; only the
	// drain goroutine touches it.
	rotateFailing bool

	indexMu sync.RWMutex // guards current and prev
	current segment      // actively-written file
	prev    segment      // previous file after a rotation; empty filePath means none
}

// NewDiskBuffer creates a buffer that writes to dir/<streamID>_<unix nanoseconds>.ts.
// maxBytes == 0 means unlimited; otherwise the file rotates when it fills,
// keeping the previous segment available for seeking.
func NewDiskBuffer(dir, streamID string, start time.Time, maxBytes int64) (*DiskBuffer, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("catchup: mkdir %s: %w", dir, err)
	}
	b := &DiskBuffer{
		streamID:  streamID,
		maxBytes:  maxBytes,
		current:   segment{filePath: newFilePath(dir, streamID, start), startTime: start},
		writeCh:   make(chan []byte, writeChanCap),
		drainDone: make(chan struct{}),
	}
	go b.drainLoop(b.writeCh, b.drainDone, nil)
	return b, nil
}

// Restart resumes writing on a stopped buffer whose drain loop has finished:
// the current file becomes prev (as a rotation does) and a new current file
// is opened, unless the current file is empty, which is reused. On failure
// the buffer stays stopped.
func (b *DiskBuffer) Restart() error {
	b.sendMu.Lock()
	defer b.sendMu.Unlock()
	if atomic.LoadInt32(&b.stopped) == 0 {
		return errors.New("catchup: restart of a running buffer")
	}
	select {
	case <-b.drainDone:
	default:
		return errors.New("catchup: restart before the buffer finished writing")
	}

	now := time.Now()
	b.indexMu.Lock()
	cur := b.current
	if cur.total == 0 {
		b.current = segment{filePath: cur.filePath, startTime: now}
	}
	b.indexMu.Unlock()
	if cur.total > 0 {
		newPath := newFilePath(filepath.Dir(cur.filePath), b.streamID, now)
		f, err := os.OpenFile(newPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return fmt.Errorf("catchup: open %s: %w", newPath, err)
		}
		_ = f.Close() // drainLoop opens it again
		b.promote(newPath, now)
	}

	b.writeCh = make(chan []byte, writeChanCap)
	b.indexMu.Lock()
	b.drainDone = make(chan struct{})
	b.indexMu.Unlock()
	b.rotateFailing = false
	atomic.StoreInt32(&b.stopped, 0)
	go b.drainLoop(b.writeCh, b.drainDone, tsutil.NewMarker())
	return nil
}

// drainLoop runs in its own goroutine and is the ONLY writer to the file.
// After a Restart, marker flags the clock jump at the start of the resumed data.
func (b *DiskBuffer) drainLoop(writeCh chan []byte, drainDone chan struct{}, marker *tsutil.Marker) {
	// Every exit, failed open and rotation included, tells readers waiting on
	// DrainDone that no more data is coming.
	defer close(drainDone)
	b.indexMu.RLock()
	path := b.current.filePath
	b.indexMu.RUnlock()

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		utils.ErrorLog("Catchup: failed to open buffer file %s: %v", path, err)
		for range writeCh {
		}
		return
	}

	var written int64
	var sinceLastSample int64

	for chunk := range writeCh {
		n, werr := f.Write(marker.Mark(chunk))
		if marker != nil && marker.Done() {
			marker = nil // the steady state costs nothing
		}
		if werr != nil {
			utils.WarnLog("Catchup: write error for stream %s: %v (continuing)", b.streamID, werr)
			continue
		}
		written += int64(n)
		sinceLastSample += int64(n)

		if sinceLastSample >= indexSampleInterval {
			b.indexMu.Lock()
			b.current.index = append(b.current.index, indexEntry{wallTime: time.Now(), byteOffset: written})
			b.current.total = written
			b.indexMu.Unlock()
			sinceLastSample = 0

			if b.maxBytes > 0 && written >= b.maxBytes {
				if newF := b.rotate(f); newF != f {
					f = newF
					written = 0
				} else if written >= 2*b.maxBytes {
					// Rotation keeps failing: stop recording rather than let one
					// file grow without bound.
					utils.ErrorLog("Catchup: stopped recording stream %s: buffer file cannot rotate", b.streamID)
					_ = f.Close()
					for range writeCh {
					}
					return
				}
			}
		} else {
			b.indexMu.Lock()
			b.current.total = written
			b.indexMu.Unlock()
		}
	}

	_ = f.Close()
	b.indexMu.Lock()
	b.current.total = written
	b.indexMu.Unlock()
}

// rotate closes oldFile, promotes current → prev, opens a new current file, and
// schedules deletion of the file evicted from prev. The caller must not hold indexMu.
func (b *DiskBuffer) rotate(oldFile *os.File) *os.File {
	b.indexMu.RLock()
	dir := filepath.Dir(b.current.filePath)
	b.indexMu.RUnlock()
	newTime := time.Now()
	newPath := newFilePath(dir, b.streamID, newTime)

	// Create the new file before switching to it: if that fails, recording
	// carries on in the current file and the next size check tries again.
	f, err := os.OpenFile(newPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		if !b.rotateFailing {
			utils.ErrorLog("Catchup: failed to open rotated buffer file %s: %v; still recording into the current file", newPath, err)
			b.rotateFailing = true
		}
		return oldFile
	}
	b.rotateFailing = false
	_ = oldFile.Close()
	b.promote(newPath, newTime)
	utils.DebugLog("Catchup: rotated buffer for stream %s → %s", b.streamID, newPath)
	return f
}

// promote makes current prev and newPath (already created) current, and
// removes the file evicted from prev after rotationGracePeriod. The caller
// must not hold indexMu.
func (b *DiskBuffer) promote(newPath string, newTime time.Time) {
	b.indexMu.Lock()
	evictPath := b.prev.filePath // evict the file that was already in prev
	b.prev = b.current           // promote current to prev
	b.current = segment{filePath: newPath, startTime: newTime}
	b.indexMu.Unlock()

	if evictPath != "" {
		grace := rotationGracePeriod
		go func() {
			time.Sleep(grace)
			if err := os.Remove(evictPath); err != nil && !os.IsNotExist(err) {
				utils.WarnLog("Catchup: failed to remove evicted buffer file %s: %v", evictPath, err)
			}
		}()
	}
}

// Write enqueues p for async disk write. Never blocks; drops if channel full.
// The caller must pass a slice that will not be mutated after this call returns
// (the drain goroutine reads it asynchronously). The pump already allocates a
// fresh chunk per read, so no copy is needed here.
func (b *DiskBuffer) Write(p []byte) { b.send(nil, p) }

// Writer returns a Write bound to the buffer's current run: once the buffer
// is stopped (and perhaps restarted) its writes are dropped, so a pump
// outliving its stream never writes into the next stream's recording.
func (b *DiskBuffer) Writer() func(p []byte) {
	b.sendMu.Lock()
	run := b.writeCh
	b.sendMu.Unlock()
	return func(p []byte) { b.send(run, p) }
}

// send enqueues p unless the buffer is stopped or, with run set, restarted
// since run.
func (b *DiskBuffer) send(run chan []byte, p []byte) {
	b.sendMu.Lock()
	defer b.sendMu.Unlock()
	if atomic.LoadInt32(&b.stopped) != 0 || (run != nil && run != b.writeCh) {
		return
	}
	select {
	case b.writeCh <- p:
	default:
		utils.WarnLog("Catchup: write channel full for stream %s, dropping %d bytes", b.streamID, len(p))
	}
}

// Stop signals the drain goroutine to finish. Safe to call multiple times.
func (b *DiskBuffer) Stop() {
	b.sendMu.Lock()
	defer b.sendMu.Unlock()
	if atomic.CompareAndSwapInt32(&b.stopped, 0, 1) {
		close(b.writeCh)
	}
}

// Delete removes all buffer files from disk. Call only after Stop().
func (b *DiskBuffer) Delete() error {
	b.Stop()
	b.indexMu.RLock()
	cur, prev := b.current.filePath, b.prev.filePath
	b.indexMu.RUnlock()
	_ = os.Remove(prev)
	return os.Remove(cur)
}

// Stopped reports whether Stop was called.
func (b *DiskBuffer) Stopped() bool { return atomic.LoadInt32(&b.stopped) != 0 }

// DrainDone is closed once the drain loop has flushed every write; Restart
// replaces it, so a reader re-reads it after it closes.
func (b *DiskBuffer) DrainDone() <-chan struct{} {
	b.indexMu.RLock()
	defer b.indexMu.RUnlock()
	return b.drainDone
}

func (b *DiskBuffer) StreamID() string { return b.streamID }

func (b *DiskBuffer) FilePath() string {
	b.indexMu.RLock()
	defer b.indexMu.RUnlock()
	return b.current.filePath
}

func (b *DiskBuffer) StartTime() time.Time {
	b.indexMu.RLock()
	defer b.indexMu.RUnlock()
	return b.current.startTime
}

// NextFile is the file that follows path in the recording: the current file
// after prev, and prev after a file already evicted from it.
func (b *DiskBuffer) NextFile(path string) string {
	b.indexMu.RLock()
	defer b.indexMu.RUnlock()
	if path == b.prev.filePath || b.prev.filePath == "" {
		return b.current.filePath
	}
	return b.prev.filePath
}

// OldestTime is when the oldest recording still in the buffer began.
func (b *DiskBuffer) OldestTime() time.Time {
	b.indexMu.RLock()
	defer b.indexMu.RUnlock()
	if b.prev.filePath != "" {
		return b.prev.startTime
	}
	return b.current.startTime
}

func (b *DiskBuffer) BytesBuffered() int64 {
	b.indexMu.RLock()
	defer b.indexMu.RUnlock()
	return b.current.total
}

// OffsetForTime returns the byte offset within the current file for t.
// Use FileForTime when a rewind may span a rotation boundary.
func (b *DiskBuffer) OffsetForTime(t time.Time) int64 {
	b.indexMu.RLock()
	defer b.indexMu.RUnlock()
	return searchIndex(b.current.index, t)
}

// FileForTime returns the file path and byte offset that best cover t.
// When t falls before the current file's start, the previous file is returned.
// The caller should continue into the current file from offset 0 after reaching EOF.
func (b *DiskBuffer) FileForTime(t time.Time) (filePath string, offset int64) {
	b.indexMu.RLock()
	defer b.indexMu.RUnlock()
	if b.prev.filePath != "" && t.Before(b.current.startTime) {
		return b.prev.filePath, searchIndex(b.prev.index, t)
	}
	return b.current.filePath, searchIndex(b.current.index, t)
}

// searchIndex binary-searches idx and returns the byte offset for t.
func searchIndex(idx []indexEntry, t time.Time) int64 {
	if len(idx) == 0 {
		return 0
	}
	pos := sort.Search(len(idx), func(i int) bool { return idx[i].wallTime.After(t) })
	pos-- // first entry AFTER t → pos-1 is what we want
	if pos < 0 {
		return 0
	}
	return idx[pos].byteOffset
}

func newFilePath(dir, streamID string, t time.Time) string {
	return filepath.Join(dir, fmt.Sprintf("%s_%d.ts", sanitizeID(streamID), t.UnixNano()))
}

func sanitizeID(id string) string {
	safe := make([]byte, 0, len(id))
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c == '/' || c == '\\' || c == ':' || c == '*' || c == '?' || c == '"' || c == '<' || c == '>' || c == '|' || c == '.' {
			safe = append(safe, '_')
		} else {
			safe = append(safe, c)
		}
	}
	return string(safe)
}
