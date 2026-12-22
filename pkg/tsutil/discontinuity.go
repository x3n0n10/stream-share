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

package tsutil

const (
	// PacketSize and SyncByte are the MPEG-TS packet length and sync byte.
	PacketSize = 188
	SyncByte   = 0x47
)

// markWindow bounds how much resumed data the marker examines: a few
// seconds at the 10 Mbps maxBytes assumes, enough for every elementary
// stream (and the PCR PID) to carry an adaptation field.
const markWindow = 4 << 20

// Marker sets the MPEG-TS discontinuity_indicator on the first packet with
// an adaptation field of each PID at the start of a resumed recording: that
// data comes from a new upstream connection whose clock (PCR/PTS) jumps.
// Packets without an adaptation field (or with an empty one) stay as they
// are; the PID's next packet with one is marked. It examines markWindow
// bytes, re-syncs on SyncByte when the data is not packet-aligned, and changes
// nothing but that one bit. Chunks may split packets anywhere.
type Marker struct {
	left   int        // bytes still examined
	pos    int        // offset in the current packet; -1 while looking for sync
	hdr    [5]byte    // bytes 0..4 of the current packet
	marked [8192]bool // by PID
}

func NewMarker() *Marker {
	return &Marker{left: markWindow, pos: -1}
}

// Done reports whether the marker has examined its whole window.
func (m *Marker) Done() bool { return m.left <= 0 }

// Mark returns chunk with the indicator set where due: a copy when it
// changes anything, since the pump shares chunks with live viewers.
func (m *Marker) Mark(chunk []byte) []byte {
	if m == nil {
		return chunk
	}
	out, copied := chunk, false
	for i := 0; i < len(chunk) && m.left > 0; i, m.left = i+1, m.left-1 {
		c := chunk[i]
		if m.pos <= 0 && c != SyncByte { // lost or not yet found sync
			m.pos = -1
			continue
		}
		if m.pos < len(m.hdr) {
			if m.pos < 0 {
				m.pos = 0
			}
			m.hdr[m.pos] = c
		} else if m.pos == len(m.hdr) { // the adaptation field's flags byte
			pid := uint16(m.hdr[1]&0x1f)<<8 | uint16(m.hdr[2])
			hasAF := m.hdr[3]&0x20 != 0 && m.hdr[4] > 0
			if hasAF && pid != 0x1fff && !m.marked[pid] {
				if !copied {
					out, copied = append([]byte(nil), chunk...), true
				}
				out[i] |= 0x80
				m.marked[pid] = true
			}
		}
		m.pos = (m.pos + 1) % PacketSize
	}
	return out
}
