package radiocard

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucasduport/stream-share/pkg/slate"
	"github.com/lucasduport/stream-share/pkg/tsutil"
)

type fakeCards struct {
	dir   string
	calls atomic.Int32

	variants sync.Map // card variants asked for
}

func (f *fakeCards) Available() bool { return true }
func (f *fakeCards) CardImage(c slate.Card) (string, error) {
	f.calls.Add(1)
	f.variants.Store(c.Variant, true)
	p := filepath.Join(f.dir, fmt.Sprintf("card-%d.jpg", f.calls.Load()))
	return p, os.WriteFile(p, []byte(cardBytes(c)), 0o644)
}
func cardBytes(c slate.Card) string {
	return fmt.Sprintf("[%s|%s|%v]", c.Name, c.LogoPath, c.Variant%2 == 1)
}

type fakeLogos struct {
	mu      sync.Mutex
	onFound func(string)
}

func (f *fakeLogos) Logo(_, _, _ string, onFound func(string)) string {
	f.mu.Lock()
	f.onFound = onFound
	f.mu.Unlock()
	return ""
}

type sink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *sink) emit(b []byte)  { s.mu.Lock(); s.buf.Write(b); s.mu.Unlock() }
func (s *sink) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.buf.String() }

// fakeFFmpeg replaces ffmpeg with a shell script for the test.
func fakeFFmpeg(t *testing.T, script string) {
	t.Helper()
	old := command
	command = func(string, ...string) *exec.Cmd { return exec.Command("sh", "-c", script) }
	t.Cleanup(func() { command = old })
}

func radioInfo(string) Info { return Info{Radio: true, Name: "Radio Example FM"} }

func newRadio(t *testing.T, info func(string) Info) (*transform, *sink, *fakeCards, *fakeLogos) {
	t.Helper()
	cards, logos, s := &fakeCards{dir: t.TempDir()}, &fakeLogos{}, &sink{}
	tr := Factory(cards, logos, info)("7", "live", s.emit)
	if tr == nil {
		t.Fatal("nil transform")
	}
	t.Cleanup(tr.Close)
	return tr.(*transform), s, cards, logos
}

func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatal("condition not met in time")
}

func TestRadioOutputIsFfmpegOutput(t *testing.T) {
	fakeFFmpeg(t, `printf FFOUT; exec cat >/dev/null`)
	tr, s, _, _ := newRadio(t, radioInfo)
	if !tr.Write([]byte("upstream")) {
		t.Fatal("Write gave up")
	}
	waitFor(t, 2*time.Second, func() bool { return s.String() == "FFOUT" })
}

// A provider sends its first seconds of audio at once, in many small chunks.
// They must all wait for ffmpeg to start, and the picture must follow at once:
// ffmpeg used to probe its inputs for five seconds or more first.
func TestRadioStartsOnBurst(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	audio, jpg := filepath.Join(dir, "a.ts"), filepath.Join(dir, "c.jpg")
	for _, args := range [][]string{
		{"-f", "lavfi", "-i", "sine=440", "-t", "2", "-c:a", "aac", "-b:a", "128k", "-f", "mpegts", audio},
		{"-f", "lavfi", "-i", "color=c=green:s=1280x720", "-frames:v", "1", jpg},
	} {
		if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	in, err := os.ReadFile(audio)
	if err != nil {
		t.Fatal(err)
	}
	s := &sink{}
	tr := Factory(fileCards(jpg), &fakeLogos{}, radioInfo)("7", "live", s.emit)
	t.Cleanup(tr.Close)
	n := 0
	for chunk := range slices.Chunk(in, tsutil.PacketSize) {
		if n++; !tr.Write(chunk) {
			t.Fatalf("gave up at chunk %d", n)
		}
	}
	waitFor(t, 3*time.Second, func() bool { return len(s.String()) > 0 })
}

// fileCards serves one existing picture.
type fileCards string

func (fileCards) Available() bool                        { return true }
func (f fileCards) CardImage(slate.Card) (string, error) { return string(f), nil }

func TestRadioGivesUpOnExit(t *testing.T) {
	fakeFFmpeg(t, `head -c 1024 >/dev/null; exit 1`)
	tr, _, _, _ := newRadio(t, radioInfo)
	chunk := make([]byte, 512)
	waitFor(t, 3*time.Second, func() bool { return !tr.Write(chunk) })
}

func TestRadioWriteNeverBlocks(t *testing.T) {
	fakeFFmpeg(t, `exec sleep 30`)
	stallTimeout = 200 * time.Millisecond
	t.Cleanup(func() { stallTimeout = 10 * time.Second })
	tr, _, _, _ := newRadio(t, radioInfo)
	start := time.Now()
	for i := 0; i < 100; i++ {
		tr.Write(make([]byte, 64<<10))
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("100 writes took %v", d)
	}
	waitFor(t, 2*time.Second, func() bool { return !tr.Write([]byte("x")) }) // stuck: gives up
	done := make(chan struct{})
	go func() { tr.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close hung")
	}
}

// An emit stuck behind slow clients must not stall Write.
func TestRadioWriteNotBlockedByEmit(t *testing.T) {
	fakeFFmpeg(t, `printf FFOUT; exec cat >/dev/null`)
	release, inEmit := make(chan struct{}), make(chan struct{}, 1)
	tr := Factory(&fakeCards{dir: t.TempDir()}, &fakeLogos{}, radioInfo)("7", "live", func([]byte) {
		select {
		case inEmit <- struct{}{}:
		default:
		}
		<-release
	})
	t.Cleanup(tr.Close)
	t.Cleanup(func() { close(release) })
	tr.Write([]byte("x"))
	select {
	case <-inEmit:
	case <-time.After(2 * time.Second):
		t.Fatal("ffmpeg output never emitted")
	}
	start := time.Now()
	for i := 0; i < 10; i++ {
		tr.Write([]byte("y"))
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("Write blocked %v behind emit", d)
	}
}

func TestRadioPictureSwitch(t *testing.T) {
	frames := filepath.Join(t.TempDir(), "frames")
	// fd 4 keeps the stdin pipe open: "<&3" replaces cat's stdin.
	fakeFFmpeg(t, `exec 4<&0; exec cat <&3 >`+frames)
	tr, _, cards, logos := newRadio(t, radioInfo)
	tr.Write([]byte("x"))
	normal := cardBytes(slate.Card{Name: "Radio Example FM"})
	read := func() string { b, _ := os.ReadFile(frames); return string(b) }
	waitFor(t, 2*time.Second, func() bool { return strings.Contains(read(), normal) })
	logos.mu.Lock()
	found := logos.onFound
	logos.mu.Unlock()
	found("/logos/a.img")
	withLogo := cardBytes(slate.Card{Name: "Radio Example FM", LogoPath: "/logos/a.img"})
	waitFor(t, 2*time.Second, func() bool { return strings.HasSuffix(read(), withLogo+withLogo) })
	if n := cards.calls.Load(); n != 2 {
		t.Fatalf("CardImage called %d times, want 2 (each picture read once)", n)
	}
}

func TestRadioFlipsEveryInterval(t *testing.T) {
	frames := filepath.Join(t.TempDir(), "frames")
	flipInterval = 50 * time.Millisecond
	t.Cleanup(func() { flipInterval = 5 * time.Minute })
	// fd 4 keeps the stdin pipe open: "<&3" replaces cat's stdin.
	fakeFFmpeg(t, `exec 4<&0; exec cat <&3 >`+frames)
	tr, _, cards, _ := newRadio(t, radioInfo)
	tr.Write([]byte("x"))
	normal := cardBytes(slate.Card{Name: "Radio Example FM"})
	flipped := cardBytes(slate.Card{Name: "Radio Example FM", Variant: 1})
	waitFor(t, 3*time.Second, func() bool {
		b, _ := os.ReadFile(frames)
		s := string(b)
		i := strings.Index(s, flipped)
		return i >= 0 && strings.Contains(s[i:], normal) && strings.Index(s, normal) < i
	})
	// Back on the normal side is a third picture, not the first one again.
	n := 0
	cards.variants.Range(func(_, _ any) bool { n++; return true })
	if n < 3 {
		t.Fatalf("%d backgrounds after two flips, want 3", n)
	}
}

func liveInfo(string) Info { return Info{Name: "Channel X"} }

func TestRadioDetectHoldsAtMost(t *testing.T) {
	started := atomic.Bool{}
	old := command
	command = func(string, ...string) *exec.Cmd { started.Store(true); return exec.Command("true") }
	t.Cleanup(func() { command = old })
	tr, s, _, _ := newRadio(t, liveInfo)
	start := time.Now()
	if !tr.Write([]byte("abc")) {
		t.Fatal("first chunk refused")
	}
	waitFor(t, 1600*time.Millisecond, func() bool { return s.String() == "abc" })
	if d := time.Since(start); d < time.Second {
		t.Fatalf("released after %v, want ~1.5s", d)
	}
	if !tr.Write([]byte("d")) || s.String() != "abcd" {
		t.Fatal("after release the stream must pass through, not give up")
	}
	if started.Load() {
		t.Fatal("ffmpeg started for a video channel")
	}
}

// psi/pat/pmt build a minimal PAT + PMT (CRC unchecked by the probe).
func psi(pid uint16, section []byte) []byte {
	p := bytes.Repeat([]byte{0xff}, tsutil.PacketSize)
	p[0], p[1], p[2], p[3], p[4] = tsutil.SyncByte, 0x40|byte(pid>>8), byte(pid), 0x10, 0
	copy(p[5:], section)
	return p
}

func patPMT(streamType byte) []byte {
	pat := psi(0, []byte{0x00, 0xb0, 13, 0, 1, 0xc1, 0, 0, 0, 1, 0xe1, 0x00, 0, 0, 0, 0})
	body := []byte{0xe1, 0x00, 0xf0, 0x00, streamType, 0xe1, 0x01, 0xf0, 0x00}
	n := 5 + len(body) + 4
	sec := append(append([]byte{0x02, 0xb0, byte(n), 0, 1, 0xc1, 0, 0}, body...), 0, 0, 0, 0)
	return append(pat, psi(0x100, sec)...)
}

func TestRadioDetectAudioOnlyStarts(t *testing.T) {
	out := filepath.Join(t.TempDir(), "in")
	fakeFFmpeg(t, `printf FF; exec cat >`+out)
	tr, s, _, _ := newRadio(t, liveInfo)
	in := patPMT(0x0f) // AAC
	if !tr.Write(in) {
		t.Fatal("Write gave up")
	}
	waitFor(t, 2*time.Second, func() bool { b, _ := os.ReadFile(out); return bytes.Equal(b, in) && s.String() == "FF" })
}

// A TV channel passes through untouched and Write never gives up, so the
// session never flags a discontinuity on the first packet clients get.
func TestRadioDetectVideoReleasesNow(t *testing.T) {
	tr, s, _, _ := newRadio(t, liveInfo)
	in := patPMT(0x1b) // H.264
	more := bytes.Repeat([]byte{tsutil.SyncByte, 1, 0, 0x10}, 47)
	if !tr.Write(in) || s.String() != string(in) {
		t.Fatal("video channel not released at once")
	}
	if !tr.Write(more) || s.String() != string(in)+string(more) {
		t.Fatal("video channel not passed through unchanged")
	}
}

func TestFactoryNilWhenUnavailable(t *testing.T) {
	f := Factory(&unavailable{}, &fakeLogos{}, radioInfo)
	if f("1", "live", func([]byte) {}) != nil {
		t.Fatal("transform without ffmpeg")
	}
	if Factory(&fakeCards{dir: t.TempDir()}, &fakeLogos{}, radioInfo)("1", "movie", func([]byte) {}) != nil {
		t.Fatal("transform for VOD")
	}
}

type unavailable struct{ fakeCards }

func (*unavailable) Available() bool { return false }

func TestInfoLookedUpLazilyOnce(t *testing.T) {
	fakeFFmpeg(t, `exec cat >/dev/null`)
	var calls atomic.Int32
	tr, _, _, _ := newRadio(t, func(id string) Info { calls.Add(1); return radioInfo(id) })
	if calls.Load() != 0 {
		t.Fatal("factory looked up info (it runs under the session lock)")
	}
	for range 3 {
		tr.Write([]byte("x"))
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("info looked up %d times, want 1", n)
	}
}
