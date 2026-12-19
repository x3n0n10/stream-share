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
	"bytes"
	"os"
	"testing"
	"time"

	"github.com/lucasduport/stream-share/pkg/tsutil"
)

// tsPacket builds one 188-byte MPEG-TS packet of pid. afLen < 0 means no
// adaptation field; otherwise an adaptation field of that length follows
// (its flags byte carries PCR_flag when pcr is set).
func tsPacket(pid uint16, afLen int, pcr bool, fill byte) []byte {
	p := bytes.Repeat([]byte{fill}, tsutil.PacketSize)
	p[0], p[1], p[2], p[3] = 0x47, byte(pid>>8)&0x1f, byte(pid), 0x10
	if afLen >= 0 {
		p[3] = 0x30
		p[4] = byte(afLen)
		if afLen > 0 {
			p[5] = 0
			if pcr {
				p[5] = 0x10
			}
		}
	}
	return p
}

// writeChunked writes data to b in odd-sized chunks, checking that b never
// changes a chunk it was given (the pump shares chunks with live viewers).
func writeChunked(t *testing.T, b *DiskBuffer, data []byte) {
	t.Helper()
	sizes := []int{7, 13, 1, 188, 5, 301, 2, 64}
	for i, off := 0, 0; off < len(data); i++ {
		n := min(sizes[i%len(sizes)], len(data)-off)
		chunk := append([]byte(nil), data[off:off+n]...)
		orig := append([]byte(nil), chunk...)
		b.Write(chunk)
		off += n
		writeAndWaitTotal(t, b, int64(off))
		if !bytes.Equal(chunk, orig) {
			t.Fatal("the buffer altered a chunk it was given")
		}
	}
}

// writeAndWaitTotal waits until the current file holds n bytes.
func writeAndWaitTotal(t *testing.T, b *DiskBuffer, n int64) {
	t.Helper()
	if !waitFor(3*time.Second, func() bool { return b.BytesBuffered() >= n }) {
		t.Fatalf("buffer stuck at %d bytes, want %d", b.BytesBuffered(), n)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// After a restart, the first packet with an adaptation field of each PID gets
// the discontinuity indicator: the resumed data comes from a new upstream
// connection whose clock jumps. Nothing else changes, before or after.
func TestRestartMarksDiscontinuity(t *testing.T) {
	b, err := NewDiskBuffer(t.TempDir(), "9", time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	var before []byte
	for i := 0; i < 4; i++ {
		before = append(before, tsPacket(0x100, 7, true, 'p')...)
		before = append(before, tsPacket(0x101, -1, false, 'v')...)
	}
	writeChunked(t, b, before)
	first := b.FilePath()
	stopDrained(b)
	time.Sleep(time.Millisecond) // distinct file names
	if err := b.Restart(); err != nil {
		t.Fatal(err)
	}

	after := []byte{0x00, 0x47, 0x12} // a partial packet: re-sync on the next one
	var want []int                    // offsets in after that get the indicator
	add := func(p []byte, mark bool) {
		if mark {
			want = append(want, len(after)+5)
		}
		after = append(after, p...)
	}
	add(tsPacket(0x101, -1, false, 'v'), false) // no adaptation field
	add(tsPacket(0x100, 7, true, 'p'), true)    // PCR PID
	add(tsPacket(0x101, 0, false, 'v'), false)  // empty adaptation field
	add(tsPacket(0x101, 1, false, 'v'), true)
	add(tsPacket(0x100, 7, true, 'p'), false) // already marked
	add(tsPacket(0x1fff, 3, false, 0xff), false)
	add(tsPacket(0x102, 2, false, 'a'), true)
	add(tsPacket(0x102, 2, false, 'a'), false)
	writeChunked(t, b, after)
	stopDrained(b)

	if got := readFile(t, first); !bytes.Equal(got, before) {
		t.Fatal("bytes before the restart changed")
	}
	expect := append([]byte(nil), after...)
	for _, off := range want {
		expect[off] |= 0x80
	}
	got := readFile(t, b.FilePath())
	if len(got) != len(expect) {
		t.Fatalf("resumed file has %d bytes, want %d", len(got), len(expect))
	}
	for i := range got {
		if got[i] != expect[i] {
			t.Fatalf("byte %d = %#x, want %#x (marked offsets %v)", i, got[i], expect[i], want)
		}
	}
	_ = b.Delete()
}

// A size rotation continues the same upstream stream: nothing is marked.
func TestRotationMarksNothing(t *testing.T) {
	b, err := NewDiskBuffer(t.TempDir(), "9", time.Now(), indexSampleInterval)
	if err != nil {
		t.Fatal(err)
	}
	first := b.FilePath()
	var data []byte
	for len(data) < indexSampleInterval+50*tsutil.PacketSize {
		data = append(data, tsPacket(uint16(0x100+len(data)/tsutil.PacketSize%3), 7, true, 'x')...)
	}
	b.Write(append([]byte(nil), data...))
	stopDrained(b)
	if b.FilePath() == first {
		t.Fatal("no rotation")
	}
	if got := append(readFile(t, first), readFile(t, b.FilePath())...); !bytes.Equal(got, data) {
		t.Fatal("a size rotation changed the recorded bytes")
	}
	_ = b.Delete()
}

