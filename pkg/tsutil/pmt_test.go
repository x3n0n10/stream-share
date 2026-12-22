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

import (
	"bytes"
	"testing"
)

// psiPacket wraps a PSI section in one TS packet (payload_unit_start, pointer
// field 0, 0xff stuffing). The section's CRC_32 is left zeroed: PMTProbe
// does not verify it.
func psiPacket(pid uint16, section []byte) []byte {
	p := make([]byte, PacketSize)
	for i := range p {
		p[i] = 0xff
	}
	p[0], p[1], p[2], p[3], p[4] = SyncByte, 0x40|byte(pid>>8), byte(pid), 0x10, 0
	copy(p[5:], section)
	return p
}

func patPacket(pmtPID uint16) []byte {
	return psiPacket(0, []byte{
		0x00, 0xb0, 13, 0, 1, 0xc1, 0, 0, // table_id, section_length=13, tsid, version, section numbers
		0, 1, 0xe0 | byte(pmtPID>>8), byte(pmtPID), // program 1 -> PMT PID
		0, 0, 0, 0, // CRC (ignored)
	})
}

// pmtSection describes streams of the given types, no descriptors.
func pmtSection(types ...byte) []byte {
	body := []byte{0xe1, 0x00, 0xf0, 0x00} // PCR PID, program_info_length=0
	for i, st := range types {
		body = append(body, st, 0xe1, byte(i+1), 0xf0, 0x00)
	}
	n := 5 + len(body) + 4
	s := append([]byte{0x02, 0xb0 | byte(n>>8), byte(n), 0, 1, 0xc1, 0, 0}, body...)
	return append(s, 0, 0, 0, 0)
}

func pmtPacket(pid uint16, types ...byte) []byte { return psiPacket(pid, pmtSection(types...)) }

// audioOnly feeds b in one go.
func audioOnly(b []byte) (bool, bool) { return new(PMTProbe).Feed(b) }

func TestPMTProbe(t *testing.T) {
	cat := func(ps ...[]byte) []byte {
		var b []byte
		for _, p := range ps {
			b = append(b, p...)
		}
		return b
	}
	pat, mp3, av := patPacket(0x100), pmtPacket(0x100, 0x03), pmtPacket(0x100, 0x1b, 0x0f)
	cases := []struct {
		name           string
		in             []byte
		decided, audio bool
	}{
		{"mp3 only", cat(pat, mp3), true, true},
		{"aac only", cat(pat, pmtPacket(0x100, 0x0f)), true, true},
		{"h264+aac", cat(pat, av), true, false},
		{"hevc", cat(pat, pmtPacket(0x100, 0x24, 0x0f)), true, false},
		{"empty pmt", cat(pat, pmtPacket(0x100)), true, false},
		{"pat only", pat, false, false},
		{"pmt before pat", cat(mp3, pat), false, false},
		{"garbage", make([]byte, 1000), false, false},
		{"nil", nil, false, false},
		{"truncated pmt", cat(pat, mp3)[:188+100], false, false},
		{"leading junk resyncs", cat([]byte{1, 2, 3}, pat, mp3), true, true},
	}
	for _, c := range cases {
		d, a := audioOnly(c.in)
		if d != c.decided || (d && a != c.audio) {
			t.Errorf("%s: got (%v,%v), want (%v,%v)", c.name, d, a, c.decided, c.audio)
		}
	}
}

func TestPMTProbeSplitFeeds(t *testing.T) {
	// A PMT too big for one packet: 40 audio streams, then a video one.
	types := bytes.Repeat([]byte{0x0f}, 40)
	sec := pmtSection(append(types, 0x1b)...)
	first := psiPacket(0x100, sec[:183])
	cont := bytes.Repeat([]byte{0xff}, PacketSize)
	cont[0], cont[1], cont[2], cont[3] = SyncByte, 0x01, 0x00, 0x11
	copy(cont[4:], sec[183:])
	// Network PID entry (program 0) first, the real program second.
	pat := psiPacket(0, []byte{0x00, 0xb0, 17, 0, 1, 0xc1, 0, 0, 0, 0, 0xe0, 0x10, 0, 1, 0xe1, 0x00, 0, 0, 0, 0})
	stream := append(append(append([]byte{9, 9}, pat...), first...), cont...)

	if d, a := audioOnly(stream); !d || a {
		t.Fatalf("whole: got (%v,%v), want (true,false)", d, a)
	}
	for _, cut := range []int{1, 100, 188 + 2, 2*188 + 50, 3*188 - 1, len(stream) - 1} {
		var p PMTProbe
		if d, _ := p.Feed(stream[:cut]); d {
			t.Fatalf("cut %d: decided before the PMT is complete", cut)
		}
		if d, a := p.Feed(stream[cut:]); !d || a {
			t.Errorf("cut %d: got (%v,%v), want (true,false)", cut, d, a)
		}
	}
	// Byte at a time.
	var p PMTProbe
	var d, a bool
	for i := range stream {
		d, a = p.Feed(stream[i : i+1])
	}
	if !d || a {
		t.Errorf("bytewise: got (%v,%v)", d, a)
	}
}
