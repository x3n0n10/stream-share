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

// videoTypes are the PMT stream_types treated as video (MPEG-1/2, MPEG-4 part 2,
// H.264, HEVC, CAVS, VC-1).
var videoTypes = map[byte]bool{0x01: true, 0x02: true, 0x10: true, 0x1b: true, 0x24: true, 0x42: true, 0xea: true}

// PMTProbe finds out from the start of a TS stream whether it carries audio
// only. Feed it the stream's bytes in order, in chunks of any size (packets
// and the PMT may straddle chunks); it looks at each byte once. CRC_32 is not
// checked. shortcut: only the first PAT program is followed.
type PMTProbe struct {
	buf       []byte // partial packet carried over, < PacketSize bytes
	pmtPID    int    // -1 until the PAT is seen (zero value: set by Feed)
	started   bool
	sec       []byte // PMT section being reassembled
	decided   bool
	audioOnly bool
}

// Feed adds the next bytes; decided turns true once the whole PMT is seen
// and stays true with the same audioOnly. An empty PMT is decided, not audio.
func (p *PMTProbe) Feed(b []byte) (decided, audioOnly bool) {
	if p.decided {
		return true, p.audioOnly
	}
	if !p.started {
		p.started, p.pmtPID = true, -1
	}
	if len(p.buf) > 0 {
		b = append(p.buf, b...)
	}
	i := 0
	for i < len(b) && !p.decided {
		if b[i] != SyncByte {
			i++
			continue
		}
		if i+PacketSize > len(b) {
			break
		}
		p.packet(b[i : i+PacketSize])
		i += PacketSize
	}
	p.buf = append(p.buf[:0], b[i:]...)
	return p.decided, p.audioOnly
}

func (p *PMTProbe) packet(pk []byte) {
	pid := int(pk[1]&0x1f)<<8 | int(pk[2])
	if pk[1]&0x80 != 0 || pk[3]&0x10 == 0 { // transport error / no payload
		return
	}
	pl := pk[4:]
	if pk[3]&0x20 != 0 { // skip adaptation field
		if int(pk[4])+1 > len(pl) {
			return
		}
		pl = pl[1+int(pk[4]):]
	}
	start := pk[1]&0x40 != 0
	switch {
	case pid == 0 && p.pmtPID < 0 && start:
		if len(pl) < 1 || int(pl[0])+1 >= len(pl) {
			return
		}
		s := pl[1+int(pl[0]):]
		if len(s) < 12 || s[0] != 0 {
			return
		}
		if int(s[8])<<8|int(s[9]) == 0 { // network PID entry, not a program: take the next
			if len(s) < 16 {
				return
			}
			s = s[4:]
		}
		p.pmtPID = int(s[10]&0x1f)<<8 | int(s[11])
	case pid == p.pmtPID:
		if start {
			if len(pl) < 1 || int(pl[0])+1 >= len(pl) {
				p.sec = nil
				return
			}
			p.sec = append(p.sec[:0], pl[1+int(pl[0]):]...)
		} else if p.sec != nil {
			p.sec = append(p.sec, pl...)
		}
		if len(p.sec) < 3 || p.sec[0] != 0x02 {
			return
		}
		total := 3 + (int(p.sec[1]&0x0f)<<8 | int(p.sec[2]))
		if len(p.sec) >= total {
			p.decided, p.audioOnly = parsePMT(p.sec[:total])
		}
	}
}

// parsePMT walks the stream loop of a complete PMT section (CRC included).
func parsePMT(s []byte) (decided, audioOnly bool) {
	if len(s) < 16 {
		return false, false
	}
	i := 12 + (int(s[10]&0x0f)<<8 | int(s[11])) // after program_info
	end := len(s) - 4
	n := 0
	for ; i+5 <= end; i += 5 + (int(s[i+3]&0x0f)<<8 | int(s[i+4])) {
		if videoTypes[s[i]] {
			return true, false
		}
		n++
	}
	return true, n > 0
}
