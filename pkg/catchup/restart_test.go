/*
 * stream-share is a project to efficiently share the use of an IPTV service.
 * Copyright (C) 2025  Lucas Duport
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU General Public License, version 3 or later.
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
	"os"
	"path/filepath"
	"testing"
	"time"
)

// filesIn lists dir's file paths.
func filesIn(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, filepath.Join(dir, e.Name()))
	}
	return out
}

// onlyFiles fails unless dir holds no file outside allowed.
func onlyFiles(t *testing.T, dir string, allowed ...string) {
	t.Helper()
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[a] = true
	}
	for _, f := range filesIn(t, dir) {
		if !ok[f] {
			t.Fatalf("lingering file %s (allowed %v)", f, allowed)
		}
	}
}

// writeAndWait writes n bytes to b and waits until they are on disk.
func writeAndWait(t *testing.T, b *DiskBuffer, n int) {
	t.Helper()
	want := b.BytesBuffered() + int64(n)
	b.Write(make([]byte, n))
	if !waitFor(3*time.Second, func() bool { return b.BytesBuffered() >= want }) {
		t.Fatalf("buffer stuck at %d bytes, want %d", b.BytesBuffered(), want)
	}
}

func stopDrained(b *DiskBuffer) {
	b.Stop()
	<-b.DrainDone()
}

// A channel restarting within the grace resumes its recording: the old file
// becomes prev and still answers for a time before the gap.
func TestStartBufferResumesStoppedBuffer(t *testing.T) {
	dir := t.TempDir()
	m := New(true, dir, 1)
	m.SetGracePeriod(50 * time.Millisecond)
	oldFile, buf := startedFile(t, m, "7")
	writeAndWait(t, buf, 4096)
	preGap := time.Now()
	m.StopBuffer("7")
	<-buf.DrainDone()
	time.Sleep(10 * time.Millisecond)

	if got := m.StartBuffer("7"); got != buf {
		t.Fatal("StartBuffer did not resume the stopped buffer")
	}
	if f, _ := buf.FileForTime(preGap); f != oldFile {
		t.Fatalf("pre-gap time maps to %s, want the old file %s", f, oldFile)
	}
	newFile := buf.FilePath()
	if newFile == oldFile {
		t.Fatal("a non-empty file should be promoted, not reused")
	}
	writeAndWait(t, buf, 4096)
	time.Sleep(100 * time.Millisecond) // past the stop's grace: resuming cancelled it
	if !exists(oldFile) || !exists(newFile) {
		t.Fatal("resumed buffer lost a file")
	}
	onlyFiles(t, dir, oldFile, newFile)

	m.Cleanup()
	onlyFiles(t, dir)
}

// Resuming a buffer whose current file is empty reuses that file, so a
// flapping provider cannot push older minutes out.
func TestRestartReusesEmptyCurrent(t *testing.T) {
	dir := t.TempDir()
	b, err := NewDiskBuffer(dir, "9", time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	file := b.FilePath()
	stopDrained(b)
	if err := b.Restart(); err != nil {
		t.Fatal(err)
	}
	if b.FilePath() != file || b.prev.filePath != "" {
		t.Fatalf("empty current not reused: current %s prev %q", b.FilePath(), b.prev.filePath)
	}
	writeAndWait(t, b, 100)
	stopDrained(b)
	onlyFiles(t, dir, file)
	if err := b.Delete(); err != nil {
		t.Fatal(err)
	}
	onlyFiles(t, dir)
}

// Restart refuses a buffer still recording.
func TestRestartRefusesRunningBuffer(t *testing.T) {
	b, err := NewDiskBuffer(t.TempDir(), "9", time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer stopDrained(b)
	if err := b.Restart(); err == nil {
		t.Fatal("Restart of a running buffer should fail")
	}
}

// A buffer resumed while held is kept while it records; once stopped again
// and released, the grace removes every file.
func TestRestartWhileHeld(t *testing.T) {
	dir := t.TempDir()
	m := New(true, dir, 1)
	m.SetGracePeriod(50 * time.Millisecond)
	_, buf := startedFile(t, m, "7")
	_, release := m.Hold("7")
	writeAndWait(t, buf, 4096)
	m.StopBuffer("7")
	<-buf.DrainDone()
	if m.StartBuffer("7") != buf {
		t.Fatal("StartBuffer did not resume the held buffer")
	}
	release()
	time.Sleep(150 * time.Millisecond)
	if m.GetBuffer("7") != buf {
		t.Fatal("a recording buffer was deleted after its read ended")
	}
	writeAndWait(t, buf, 4096)
	m.StopBuffer("7")
	if !waitFor(time.Second, func() bool { return len(filesIn(t, dir)) == 0 }) {
		t.Fatalf("files left after the grace: %v", filesIn(t, dir))
	}
}

// A size rotation after a restart evicts the oldest file and removes it
// after the rotation grace; only current, prev and that file ever exist.
func TestRotationAfterRestart(t *testing.T) {
	orig := rotationGracePeriod
	rotationGracePeriod = 50 * time.Millisecond
	t.Cleanup(func() { rotationGracePeriod = orig })

	dir := t.TempDir()
	b, err := NewDiskBuffer(dir, "9", time.Now(), indexSampleInterval)
	if err != nil {
		t.Fatal(err)
	}
	first := b.FilePath()
	writeAndWait(t, b, 4096)
	stopDrained(b)
	time.Sleep(time.Millisecond) // distinct file names
	if err := b.Restart(); err != nil {
		t.Fatal(err)
	}
	second := b.FilePath()
	b.Write(make([]byte, indexSampleInterval)) // fills it: rotation
	if !waitFor(time.Second, func() bool { return b.FilePath() != second }) {
		t.Fatal("no rotation after the restart")
	}
	third := b.FilePath()
	if b.prev.filePath != second {
		t.Fatalf("prev = %s, want %s", b.prev.filePath, second)
	}
	onlyFiles(t, dir, first, second, third)
	if !waitFor(time.Second, func() bool { return !exists(first) }) {
		t.Fatal("evicted file not removed after the rotation grace")
	}
	stopDrained(b)
	if err := b.Delete(); err != nil {
		t.Fatal(err)
	}
	onlyFiles(t, dir)
}

// A writer bound to one run of the buffer (a pump outliving its stream)
// cannot write into the resumed recording.
func TestStaleWriterDropped(t *testing.T) {
	b, err := NewDiskBuffer(t.TempDir(), "9", time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	stale := b.Writer()
	stopDrained(b)
	if err := b.Restart(); err != nil {
		t.Fatal(err)
	}
	stale(make([]byte, 100))
	b.Writer()(make([]byte, 10))
	if !waitFor(time.Second, func() bool { return b.BytesBuffered() == 10 }) {
		t.Fatalf("buffered %d bytes, want only the current run's 10", b.BytesBuffered())
	}
	stopDrained(b)
	if b.BytesBuffered() != 10 {
		t.Fatalf("buffered %d bytes after the drain, want 10", b.BytesBuffered())
	}
	_ = b.Delete()
}

// Two restarts with data evict the first file, which goes after the rotation
// grace; NextFile walks the files in recording order.
func TestRestartTwiceEvicts(t *testing.T) {
	orig := rotationGracePeriod
	rotationGracePeriod = 50 * time.Millisecond
	t.Cleanup(func() { rotationGracePeriod = orig })

	dir := t.TempDir()
	b, err := NewDiskBuffer(dir, "9", time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for i := 0; i < 3; i++ {
		if i > 0 {
			stopDrained(b)
			time.Sleep(time.Millisecond) // distinct file names
			if err := b.Restart(); err != nil {
				t.Fatal(err)
			}
		}
		files = append(files, b.FilePath())
		writeAndWait(t, b, 100)
	}
	first, second, third := files[0], files[1], files[2]
	if b.NextFile(first) != second || b.NextFile(second) != third {
		t.Fatalf("NextFile(first)=%s NextFile(second)=%s, want %s, %s", b.NextFile(first), b.NextFile(second), second, third)
	}
	onlyFiles(t, dir, first, second, third)
	if !waitFor(time.Second, func() bool { return !exists(first) }) {
		t.Fatal("the evicted first file was not removed after the rotation grace")
	}
	stopDrained(b)
	_ = b.Delete()
	onlyFiles(t, dir)
}
