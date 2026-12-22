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

package radiocard

import "time"

// A live channel's PMT is awaited at most this long / this much before its
// bytes go out untouched.
var holdMax = 1500 * time.Millisecond

const holdBytes = 512 << 10

// detect holds chunk until the PMT says whether the channel is audio only.
func (t *transform) detect(chunk []byte) bool {
	t.held = append(t.held, chunk...)
	if t.holdEnd == nil {
		t.holdEnd = time.AfterFunc(holdMax, t.holdExpired)
	}
	decided, audio := t.probe.Feed(chunk)
	switch {
	case decided && audio:
		t.holdEnd.Stop()
		held := t.held
		t.held = nil
		if !t.startWith(held) {
			t.state = passthrough
			t.emit(held)
		}
	case decided || len(t.held) >= holdBytes:
		t.release()
	}
	return true
}

func (t *transform) holdExpired() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state == detecting {
		t.release()
	}
}

// release emits the held bytes raw and passes the stream through from now
// on. Not giving up keeps the session from flagging a discontinuity on a TV
// channel's untouched stream.
func (t *transform) release() {
	t.holdEnd.Stop()
	t.state = passthrough
	t.emit(t.held)
	t.held = nil
}
