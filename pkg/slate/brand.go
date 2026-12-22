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

package slate

import (
	"embed"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"

	"github.com/lucasduport/stream-share/pkg/utils"
)

// StreamShare look, shared by the error slate and the radio card. The pictures
// come from tools/slate-assets; the fonts are the Suite's
// (with more scripts), under the licences next to them.
//
//go:embed assets
var assetFS embed.FS

// designVersion is part of every cache key. Bump it when the look changes, or
// viewers keep getting cached slates in the old look.
const designVersion = "3"

const (
	fontDisplay = "Manrope-800.ttf"
	fontBody    = "Inter-400.ttf"
	fontMedium  = "Inter-500.ttf"
	fontLabel   = "Inter-600.ttf"

	colorText   = "0xEAF5EC"
	colorMuted  = "0xC3D3C8"
	colorAccent = "0x9BF89F"

	// Left edge of the text column.
	textX        = 80
	flippedTextX = 568
)

// backgroundInputs are the pictures background needs, as its first inputs.
var backgroundInputs = []string{"-i", "beams.png", "-i", "shade.png", "-i", "brand.png"}

// background returns the graph for the logo over a random part of the beams, so
// no two renders look quite the same. The logo sits above the
// text; flipped mirrors the beams and centres the logo on the screen.
func background(flipped bool) string {
	flip, x := "", strconv.Itoa(textX)
	if flipped {
		flip, x = ",hflip", "(W-w)/2"
	}
	return fmt.Sprintf("[0]crop=1280:720:(iw-1280)*%.3f:(ih-720)*%.3f[beams];[beams][1]overlay=format=auto%s[bg];[bg][2]overlay=%s:64:format=auto",
		rand.Float64(), rand.Float64(), flip, x)
}

// writeAssets puts the embedded pictures and fonts in dir, where ffmpeg reads
// them. Files already there with the same content are left alone.
func writeAssets(dir string) error {
	entries, err := assetFS.ReadDir("assets")
	if err != nil {
		return err
	}
	for _, e := range entries {
		want, err := assetFS.ReadFile("assets/" + e.Name())
		if err != nil {
			return err
		}
		dst := filepath.Join(dir, e.Name())
		if have, err := os.ReadFile(dst); err == nil && string(have) == string(want) {
			continue
		}
		if err := utils.WriteFileAtomic(dst, want); err != nil {
			return err
		}
	}
	return nil
}

// face is a font ffmpeg can load by path and we can measure.
type face struct {
	path string // as written in the filter; embedded fonts are relative to the cache dir
	font *sfnt.Font
}

var faces sync.Map // name or path -> *face

// loadFace parses a font once. name is an embedded font or a path on disk.
func loadFace(name string) *face {
	if f, ok := faces.Load(name); ok {
		return f.(*face)
	}
	data, err := assetFS.ReadFile("assets/" + name)
	if err != nil {
		data, _ = os.ReadFile(name)
	}
	parsed, _ := sfnt.Parse(data) // nil on error: width then falls back to an estimate
	f, _ := faces.LoadOrStore(name, &face{path: name, font: parsed})
	return f.(*face)
}

// faceFor returns the branded font when it has every character of text, else
// DejaVu Sans, which covers more scripts and symbols. Mixing fonts within one
// text would look worse than one plain line.
func faceFor(name, text string) *face {
	f := loadFace(name)
	if _, complete := f.width(text, 10); complete {
		return f
	}
	return loadFace(fontFile())
}

// width returns the width of text in pixels, and whether the font has every
// character in it.
func (f *face) width(text string, size int) (px int, complete bool) {
	if f.font == nil {
		return len([]rune(text)) * size * 2 / 3, false
	}
	var buf sfnt.Buffer
	var total fixed.Int26_6
	complete = true
	for _, r := range text {
		g, err := f.font.GlyphIndex(&buf, r)
		if err != nil || g == 0 {
			complete = false
		}
		adv, err := f.font.GlyphAdvance(&buf, g, fixed.I(size), font.HintingNone)
		if err != nil {
			adv = fixed.I(size)
		}
		total += adv
	}
	return total.Ceil(), complete
}

// block is text wrapped at a size that fits its column.
type block struct {
	lines []string
	size  int
	face  *face
	color string
}

// layout wraps text into maxLines lines of at most width pixels, at the largest
// of sizes (big to small) that needs no truncation. The smallest one truncates.
func layout(text, fontName, color string, width, maxLines int, sizes ...int) block {
	b := block{face: faceFor(fontName, text), color: color}
	whole := strings.Join(strings.Fields(text), " ")
	for _, b.size = range sizes {
		b.lines = wrap(text, maxLines, func(s string) bool {
			w, _ := b.face.width(s, b.size)
			return w <= width
		})
		if strings.Join(b.lines, " ") == whole {
			break
		}
	}
	return b
}

// lineHeight is the distance between baselines.
func (b block) lineHeight() int { return b.size * 115 / 100 }

// height is the space the block takes, 0 when it has no text.
func (b block) height() int { return len(b.lines) * b.lineHeight() }

// draw returns one drawtext filter per line, with the block's top left at x, y.
// max_glyph_a puts lines on a shared baseline whatever letters they hold.
func (b block) draw(x, y int) []string {
	var out []string
	for i, l := range b.lines {
		baseline := y + i*b.lineHeight() + b.size*92/100
		out = append(out, fmt.Sprintf("drawtext=fontfile=%s:text='%s':fontcolor=%s:fontsize=%d:x=%d:y=%d-max_glyph_a",
			b.face.path, l, b.color, b.size, x, baseline))
	}
	return out
}
