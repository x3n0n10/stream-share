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

package session

// Transform rewrites a stream's bytes before they reach clients, the disk
// buffer and probe taps (e.g. a radio station card). Write takes ownership of
// chunk, must never block, and returns false once the transform has given
// up: the session then emits the raw stream from that chunk on, marking a
// discontinuity once if the transform had emitted anything (so a transform
// that passes raw bytes through should keep doing so rather than give up).
// Close is called once, when the stream's pump ends; emit is never called
// after Close returns.
type Transform interface {
	Write(chunk []byte) bool
	Close()
}

// TransformFactory makes the transform for a stream a client starts, or nil
// for none. emit sends output to the stream's clients, disk buffer and taps;
// it may be called from any goroutine.
type TransformFactory func(streamID, streamType string, emit func([]byte)) Transform

// SetTransformFactory sets the factory consulted for each new stream.
func (sm *SessionManager) SetTransformFactory(f TransformFactory) {
	sm.streamLock.Lock()
	sm.transformFactory = f
	sm.streamLock.Unlock()
}
