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

// Package slate renders short MPEG-TS "error slate" clips with ffmpeg, so a
// viewer whose provider failed sees the reason on screen instead of a frozen
// picture. Clips are cached on disk keyed by their rendered text, because the
// same handful of errors recur constantly.
package slate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lucasduport/stream-share/pkg/utils"
)

const (
	// ClipSeconds is the length of a generated clip. Longer clips mean the loop
	// boundary (where TS continuity counters restart) is hit less often.
	ClipSeconds = 15
	// MuxRateBitsPerSec must match the -muxrate below; callers pace playback
	// against it so the clip is delivered in real time rather than all at once.
	MuxRateBitsPerSec = 2_000_000

	genTimeout    = 60 * time.Second
	errorWidth    = 960 // pixels; keeps text off the bright end of the beams
	maxFieldChars = 250 // more than fits on a slate, so layout does the visible cut, with an ellipsis
)

// fontCandidates are the usual locations of DejaVu Sans, used for names the
// branded fonts have no characters for. The Alpine path comes
// first because that is what the shipped image installs (ttf-dejavu), but the
// binary is also run directly during development, where the distro layout
// differs — hardcoding one path would silently disable slates there.
var fontCandidates = []string{
	"/usr/share/fonts/ttf-dejavu/DejaVuSans.ttf",      // Alpine: ttf-dejavu
	"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf", // Debian/Ubuntu: fonts-dejavu-core
	"/usr/share/fonts/dejavu/DejaVuSans.ttf",          // Fedora/RHEL
	"/usr/share/fonts/TTF/DejaVuSans.ttf",             // Arch
}

var (
	fontOnce     sync.Once
	resolvedFont string
)

// fontFile returns the first DejaVu Sans found on this system, or "" if none.
func fontFile() string {
	fontOnce.Do(func() {
		for _, p := range fontCandidates {
			if _, err := os.Stat(p); err == nil {
				resolvedFont = p
				return
			}
		}
	})
	return resolvedFont
}

// View is the resolved, ready-to-render content of a slate.
type View struct {
	Code    string // "403"; empty for transport failures
	Meaning string // "Forbidden"; may be empty
	Message string // custom operator-authored message
	Channel string // channel name, for context
}

// Generator renders and caches slate clips.
type Generator struct {
	dir       string
	available bool
	// inFlight serializes renders per cache key so duplicate requests spawn one
	// ffmpeg, mirroring the inProgressDownloads guard in pkg/server. Entries are
	// never evicted, which is fine: the key space is the set of distinct error
	// messages, not something user input can grow without bound.
	inFlight sync.Map // cache key -> *sync.Mutex
}

// lockKey serializes work on a cache key and returns the unlock func.
func (g *Generator) lockKey(key string) func() {
	actual, _ := g.inFlight.LoadOrStore(key, &sync.Mutex{})
	mu := actual.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// New probes for a usable ffmpeg and returns a Generator. When ffmpeg is missing
// or cannot render, Available() reports false and callers fall back to their
// previous behavior.
func New(dir string) *Generator {
	// Absolute, because ffmpeg runs inside dir (see runFFmpeg).
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	g := &Generator{dir: dir}

	if _, err := exec.LookPath("ffmpeg"); err != nil {
		utils.WarnLog("Error slate: ffmpeg not found on PATH; error slates are disabled")
		return g
	}
	if fontFile() == "" {
		utils.WarnLog("Error slate: no DejaVu Sans font found in %v; error slates are disabled. Install the ttf-dejavu package.", fontCandidates)
		return g
	}

	g.available = true
	return g
}

// Available reports whether slates can actually be rendered.
func (g *Generator) Available() bool { return g != nil && g.available }

// Clip returns the path to a cached clip for v, rendering it if needed.
// Concurrent callers for the same content wait for a single render rather than
// each spawning ffmpeg.
func (g *Generator) Clip(v View) (string, error) {
	if !g.Available() {
		return "", fmt.Errorf("slate: ffmpeg unavailable")
	}

	code := sanitize(v.Code)
	meaning := sanitize(v.Meaning)
	message := sanitize(v.Message)
	channel := sanitize(v.Channel)

	key := hashView(code, meaning, message, channel)
	return g.cached(key, ".ts", func(out string) error {
		return g.render(out, code, meaning, message, channel)
	})
}

// cached returns the path of the cache file key+ext, calling render(out) to
// create it when missing. Concurrent callers for the same key wait for a
// single render rather than each spawning ffmpeg.
func (g *Generator) cached(key, ext string, render func(out string) error) (string, error) {
	if !g.Available() {
		return "", fmt.Errorf("slate: ffmpeg unavailable")
	}
	out := filepath.Join(g.dir, key+ext)

	// Serialize per-key so duplicate requests render once.
	defer g.lockKey(key)()

	if fi, err := os.Stat(out); err == nil && fi.Size() > 0 {
		return out, nil
	}
	if err := os.MkdirAll(g.dir, 0o755); err != nil {
		return "", fmt.Errorf("slate: mkdir %s: %w", g.dir, err)
	}
	if err := writeAssets(g.dir); err != nil {
		return "", fmt.Errorf("slate: write assets: %w", err)
	}
	if err := render(out); err != nil {
		// Never leave a partial file behind — it would be served as a valid clip.
		_ = os.Remove(out)
		return "", err
	}
	utils.DebugLog("Slate: rendered %s", out)
	return out, nil
}

// runFFmpeg runs ffmpeg with args under the generation timeout. It runs in the
// cache dir so filters name fonts without a path, which would need escaping.
func (g *Generator) runFFmpeg(args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), genTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	cmd.Dir = g.dir
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("slate: ffmpeg failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// PruneCache removes cached slate clips whose modification time is older than
// maxAge. Slates are keyed by error and re-rendered on demand, so pruning is
// always safe — a still-relevant clip is simply regenerated the next time that
// error occurs. A missing directory is not an error.
func PruneCache(dir string, maxAge time.Duration) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	cutoff := time.Now().Add(-maxAge)
	removed := 0
	for _, e := range entries {
		if e.IsDir() || (!strings.HasSuffix(e.Name(), ".ts") && !strings.HasSuffix(e.Name(), ".jpg")) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if err := os.Remove(filepath.Join(dir, e.Name())); err == nil {
				removed++
			}
		}
	}
	return removed, nil
}

// render shells out to ffmpeg. Arguments are passed as a slice (never through a
// shell) and every interpolated string has been sanitized by the caller.
func (g *Generator) render(out, code, meaning, message, channel string) error {
	args := append([]string{"-hide_banner", "-loglevel", "error", "-y"}, backgroundInputs...)
	args = append(args,
		"-f", "lavfi", "-i", "anullsrc=channel_layout=stereo:sample_rate=48000",
		// Players assume BT.709 for HD; without this the greens shift.
		// The picture is composed once and then repeated.
		"-filter_complex", background(false)+","+buildFilter(code, meaning, message, channel)+
			",scale=out_color_matrix=bt709:out_range=tv,format=yuv420p,loop=loop=-1:size=1,fps=25[v]",
		"-map", "[v]", "-map", "3:a",
		"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
		"-c:v", "libx264", "-preset", "ultrafast", "-tune", "stillimage",
		"-g", "25", "-b:v", "800k",
		"-c:a", "aac", "-b:a", "64k", "-ar", "48000", "-ac", "2",
		"-shortest", "-t", fmt.Sprintf("%d", ClipSeconds),
		"-f", "mpegts", "-muxrate", fmt.Sprintf("%d", MuxRateBitsPerSec),
		out,
	)

	return g.runFFmpeg(args)
}

// buildFilter assembles the drawtext chain: error code, meaning and message as
// one block centred vertically, the channel at the bottom. Empty fields take no
// space.
//
// Every field is sanitized here rather than trusting the caller: this is the
// only place text becomes filter syntax, so making it safe by construction means
// no future caller can introduce an injection. sanitize is idempotent, so the
// caller sanitizing first (for the cache key) costs nothing.
func buildFilter(code, meaning, message, channel string) string {
	code, meaning = sanitize(code), sanitize(meaning)
	message, channel = sanitize(message), sanitize(channel)

	label, headline := "", meaning
	if code != "" {
		label = "Error " + code
	}
	if headline == "" {
		label, headline = "", label
	}
	if headline == "" && message == "" && channel == "" {
		headline = "Stream unavailable"
	}

	const gap, centreY, channelY = 14, 372, 622
	var blocks []block
	total := -gap
	for _, b := range []block{
		layout(label, fontLabel, colorAccent, errorWidth, 1, 34),
		layout(headline, fontDisplay, colorText, errorWidth, 2, 104, 84, 68),
		layout(message, fontBody, colorMuted, errorWidth, 3, 36),
	} {
		if len(b.lines) > 0 {
			blocks = append(blocks, b)
			total += b.height() + gap
		}
	}

	var filters []string
	y := centreY - total/2
	for _, b := range blocks {
		filters = append(filters, b.draw(textX, y)...)
		y += b.height() + gap
	}
	filters = append(filters, layout(channel, fontMedium, colorText, errorWidth, 1, 30).draw(textX, channelY)...)
	return strings.Join(filters, ",")
}

// safePunct are ASCII punctuation characters that carry no meaning to ffmpeg's
// filter parser. Deliberately absent: ':' (option separator), '\” (string
// delimiter), '\\' (escape), '%' (expansion), and '[' / ']' (filter pad labels).
const safePunct = " .,()-_/?!&+#@"

// safeSymbols are decorative characters common in IPTV channel names that DejaVu
// Sans is known to contain. Symbols outside this set are dropped rather than
// passed through, because a glyph the font lacks renders as a placeholder box
// (most emoji, e.g. the football and clapperboard, do exactly that) which looks
// broken on screen.
const safeSymbols = "★☆●○◆◇■□▲▼▶◀•·|"

// sanitize reduces text to characters that are safe inside an ffmpeg filter
// string and that the font can actually draw. Unsafe characters are dropped
// rather than escaped, since escaping rules vary between ffmpeg versions. This
// applies to operator-authored catalog text as much as to provider strings.
//
// Letters, digits and combining marks from any script are kept: channel names
// are routinely non-ASCII ("Télé Monte Carlo", "Спорт 1"), and DejaVu Sans
// covers Latin, Cyrillic and Greek, so stripping them would mangle real names.
func sanitize(s string) string {
	var b strings.Builder
	lastSpace := false
	for _, r := range s {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r), unicode.IsMark(r),
			strings.ContainsRune(safeSymbols, r):
			b.WriteRune(r)
			lastSpace = false
		case strings.ContainsRune(safePunct, r):
			if r == ' ' {
				if lastSpace || b.Len() == 0 {
					continue
				}
				lastSpace = true
			} else {
				lastSpace = false
			}
			b.WriteRune(r)
		default:
			// Filter syntax, control characters, and glyphs the font lacks all
			// collapse to a space so words do not run together.
			if !lastSpace && b.Len() > 0 {
				b.WriteRune(' ')
				lastSpace = true
			}
		}
	}

	// Truncate by runes, not bytes: slicing a multi-byte character in half would
	// emit invalid UTF-8 into the filter string.
	return truncateRunes(strings.TrimSpace(b.String()), maxFieldChars)
}

// truncateRunes limits s to n characters, counting runes rather than bytes.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n]))
}

// wrap splits text into at most maxLines lines for which fits is true, breaking
// on spaces. The final line is ellipsised if text remains.
func wrap(text string, maxLines int, fits func(string) bool) []string {
	var lines []string
	current := ""

	for _, w := range strings.Fields(text) {
		candidate := w
		if current != "" {
			candidate = current + " " + w
		}
		if fits(candidate) {
			current = candidate
			continue
		}

		// Word does not fit on the current line.
		if current != "" {
			lines = append(lines, current)
		}
		if len(lines) == maxLines {
			lines[maxLines-1] = shorten(lines[maxLines-1], "...", fits)
			return lines
		}
		// A single word longer than the line would loop forever otherwise.
		current = shorten(w, "", fits)
	}

	if current != "" {
		lines = append(lines, current)
	}
	return lines
}

// shorten cuts s, by runes, until it fits with suffix appended.
func shorten(s, suffix string, fits func(string) bool) string {
	r := []rune(s)
	for len(r) > 1 && !fits(string(r)+suffix) {
		r = r[:len(r)-1]
	}
	return strings.TrimSpace(string(r)) + suffix
}

// hashView keys the cache on exactly what will be rendered.
func hashView(code, meaning, message, channel string) string {
	return hashParts(code, meaning, message, channel)
}

// hashParts keys the cache on the design and the "|"-joined parts.
func hashParts(parts ...string) string {
	sum := sha256.Sum256([]byte(designVersion + "|" + strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:])[:16]
}
