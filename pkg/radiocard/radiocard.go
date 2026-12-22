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

// Package radiocard turns an audio-only (radio) live stream into a video
// stream showing a station card (logo + name), so TV players show a picture.
package radiocard

import (
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lucasduport/stream-share/pkg/radiologo"
	"github.com/lucasduport/stream-share/pkg/session"
	"github.com/lucasduport/stream-share/pkg/slate"
	"github.com/lucasduport/stream-share/pkg/tsutil"
	"github.com/lucasduport/stream-share/pkg/utils"
)

// Info is what the catalog says about a stream.
type Info struct {
	Radio         bool
	Name, LogoURL string
}

// Cards renders station cards (slate.Generator).
type Cards interface {
	Available() bool
	CardImage(slate.Card) (string, error)
}

// Logos finds station logos (radiologo.Finder).
type Logos interface {
	Logo(key, name, providerURL string, onFound func(string)) string
}

// queueLen is the chunks held while ffmpeg starts: a provider's opening burst
// can come in hundreds of small ones. A stuck ffmpeg is caught by stallTimeout instead.
const queueLen = 4096

var (
	command      = exec.Command
	stallTimeout = 10 * time.Second
	flipInterval = 5 * time.Minute // burn-in guard: everything on the card moves
)

// ffmpegArgs: TS on stdin, JPEG stills on fd 3, out a 1 fps H.264 + copied audio TS.
// The probe limits matter: by default ffmpeg studies each live input for five
// seconds or more before it puts out anything.
var ffmpegArgs = []string{"-hide_banner", "-loglevel", "error", "-nostdin",
	"-analyzeduration", "1M", "-f", "mpegts", "-i", "pipe:0",
	"-probesize", "32", "-analyzeduration", "0", "-f", "image2pipe", "-framerate", "1", "-i", "pipe:3",
	"-map", "1:v", "-map", "0:a", "-c:a", "copy",
	"-c:v", "libx264", "-preset", "veryfast", "-tune", "stillimage,zerolatency", "-pix_fmt", "yuv420p",
	"-g", "1", "-r", "1", "-f", "mpegts", "pipe:1"}

// Factory returns the session transform factory: live streams only, and only
// when cards can be rendered.
func Factory(cards Cards, logos Logos, info func(streamID string) Info) session.TransformFactory {
	return func(streamID, streamType string, emit func([]byte)) session.Transform {
		if streamType != "live" || !cards.Available() {
			return nil
		}
		// info is resolved on the first Write: the factory runs under the session lock.
		return &transform{cards: cards, logos: logos, id: streamID, lookup: info,
			emit: emit, probe: new(tsutil.PMTProbe), stop: make(chan struct{})}
	}
}

type transform struct {
	cards      Cards
	logos      Logos
	id, name   string
	lookup     func(string) Info // nil once info is resolved
	info       Info
	emit       func([]byte)
	queue      chan []byte
	stop       chan struct{}
	wg         sync.WaitGroup
	cmd        *exec.Cmd
	giveUpOnce sync.Once

	mu      sync.Mutex // Write/Close vs the hold timer
	state   int
	probe   *tsutil.PMTProbe
	held    []byte
	holdEnd *time.Timer

	dead atomic.Bool // given up: Write refuses, readLoop stops emitting

	picMu sync.Mutex
	logo  string
	pic   []byte // current picture
	flip  int    // flip count pic belongs to
	first int    // random card variant to start from
}

const (
	detecting = iota
	running
	passthrough // not a radio stream: raw bytes go out through emit, never gives up
	raw         // gave up or closed: Write returns false
)

func (t *transform) Write(chunk []byte) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch t.state {
	case detecting:
		if t.lookup != nil {
			t.info = t.lookup(t.id)
			t.lookup = nil
			if t.name, _ = radiologo.CleanName(t.info.Name); t.name == "" {
				t.name = t.info.Name
			}
		}
		if t.info.Radio {
			return t.startWith(chunk)
		}
		return t.detect(chunk)
	case running:
		if t.dead.Load() {
			return false
		}
		select {
		case t.queue <- chunk:
			return true
		default:
			t.giveUp("ffmpeg is not keeping up")
			return false
		}
	case passthrough:
		t.emit(chunk)
		return true
	}
	return false
}

// startWith starts ffmpeg and queues b; on failure the caller's chunk falls back to raw.
func (t *transform) startWith(b []byte) bool {
	if err := t.start(); err != nil {
		t.state = raw
		utils.WarnLog("Radio card: stream %s shown without a card (%v)", t.id, err)
		return false
	}
	t.state = running
	t.queue <- b // empty queue: cannot block
	return true
}

// giveUp stops ffmpeg for good; reason "" means a normal Close (not logged).
// Lock-free so Write never waits behind an emit to slow clients. shortcut: an
// ffmpeg chunk already past readLoop's dead check may still go out right after
// the first raw chunk; Close's wg.Wait is what guarantees no emit after Close.
func (t *transform) giveUp(reason string) {
	t.dead.Store(true)
	t.giveUpOnce.Do(func() {
		if reason != "" {
			utils.WarnLog("Radio card: stream %s falls back to plain audio: %s", t.id, reason)
		}
		close(t.stop)
		if t.cmd != nil {
			_ = t.cmd.Process.Kill()
		}
	})
}

// Close stops ffmpeg and its goroutines; nothing is emitted after it returns.
func (t *transform) Close() {
	t.mu.Lock()
	t.state = raw
	if t.holdEnd != nil {
		t.holdEnd.Stop()
	}
	t.mu.Unlock()
	t.giveUp("")
	t.wg.Wait()
}

func (t *transform) start() (err error) {
	t.picMu.Lock()
	t.logo = t.logos.Logo(t.id, t.info.Name, t.info.LogoURL, t.logoFound) // "" = generic icon until onFound
	t.first = 2 * rand.IntN(100)                                          // even: start with the unmirrored card
	err = t.renderLocked()
	t.picMu.Unlock()
	if err != nil {
		return err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	defer func() { _ = pr.Close() }()
	cmd := command("ffmpeg", ffmpegArgs...) // name and logo never reach the args
	cmd.ExtraFiles = []*os.File{pr}
	var stdin io.WriteCloser
	defer func() {
		if err != nil {
			_ = pw.Close()
			if stdin != nil {
				_ = stdin.Close()
			}
		}
	}()
	if stdin, err = cmd.StdinPipe(); err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	t.cmd = cmd
	t.queue = make(chan []byte, queueLen)
	t.wg.Add(3)
	go t.writeLoop(stdin)
	go t.pictureLoop(pw)
	go t.readLoop(stdout)
	return nil
}

func (t *transform) writeLoop(stdin io.WriteCloser) {
	defer t.wg.Done()
	defer func() { _ = stdin.Close() }()
	for {
		select {
		case <-t.stop:
			return
		case b := <-t.queue:
			stuck := time.AfterFunc(stallTimeout, func() { t.giveUp("ffmpeg is stuck") })
			_, err := stdin.Write(b)
			stuck.Stop()
			if err != nil {
				t.giveUp("ffmpeg input: " + err.Error())
				return
			}
		}
	}
}

// pictureLoop offers pictures without pacing them: ffmpeg takes one per second
// of audio, so a burst of audio goes straight through to the player.
func (t *transform) pictureLoop(pw *os.File) {
	defer t.wg.Done()
	defer func() { _ = pw.Close() }()
	began := time.Now()
	for {
		if _, err := pw.Write(t.picture(int(time.Since(began) / flipInterval))); err != nil {
			t.giveUp("ffmpeg picture input: " + err.Error())
			return
		}
		select {
		case <-t.stop:
			return
		default:
		}
	}
}

func (t *transform) readLoop(stdout io.Reader) {
	defer t.wg.Done()
	buf := make([]byte, 64<<10)
	for {
		n, err := stdout.Read(buf)
		if n > 0 {
			if !t.dead.Load() {
				t.emit(append([]byte(nil), buf[:n]...))
			}
		}
		if err != nil {
			break
		}
	}
	werr := t.cmd.Wait()
	if werr == nil {
		t.giveUp("ffmpeg exited")
	} else {
		t.giveUp("ffmpeg: " + werr.Error())
	}
}

// picture returns the card after n flips. Each flip mirrors it
// and takes another background. If it fails to render, the previous card stays up.
func (t *transform) picture(n int) []byte {
	t.picMu.Lock()
	defer t.picMu.Unlock()
	if n != t.flip {
		t.flip = n
		_ = t.renderLocked()
	}
	return t.pic
}

// renderLocked renders the card for the current flip and logo into pic.
func (t *transform) renderLocked() error {
	p, err := t.cards.CardImage(slate.Card{Name: t.name, LogoPath: t.logo, Variant: t.first + t.flip})
	if err != nil {
		return err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	t.pic = b
	return nil
}

// logoFound swaps in the logo card.
func (t *transform) logoFound(path string) {
	t.picMu.Lock()
	defer t.picMu.Unlock()
	old := t.logo
	t.logo = path
	if t.renderLocked() != nil {
		t.logo = old
	}
}
