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
	"bytes"
	"fmt"
	"image"
	pngenc "image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCardFilterWrapsLongName(t *testing.T) {
	f := cardFilter(strings.Repeat("radio ", 40), false, false)
	if n := strings.Count(f, "drawtext="); n != cardNameLines {
		t.Fatalf("want %d name lines, got %d: %s", cardNameLines, n, f)
	}
	if !strings.Contains(f, "...':fontcolor=") {
		t.Fatalf("last line not ellipsised: %s", f)
	}
}

func TestCardFilterSanitizesName(t *testing.T) {
	f := cardFilter(`a'b:c%d\e`, false, false)
	text := f[strings.Index(f, "text='")+6 : strings.Index(f, "':fontcolor")]
	if strings.ContainsAny(text, `':%\`) {
		t.Fatalf("unsafe chars in name text %q", text)
	}
}

func TestCardFilterFlippedSwapsSides(t *testing.T) {
	for _, logo := range []bool{false, true} {
		n, f := cardFilter("X", logo, false), cardFilter("X", logo, true)
		if !strings.Contains(n, "overlay=W-w-80:") || !strings.Contains(n, fmt.Sprintf(":x=%d:", textX)) {
			t.Fatalf("normal: %s", n)
		}
		if !strings.Contains(f, "overlay=80:(H-h)/2") || !strings.Contains(f, fmt.Sprintf(":x=%d:", flippedTextX)) {
			t.Fatalf("flipped: %s", f)
		}
	}
}

func TestCardImageCachesByContent(t *testing.T) {
	requireFFmpeg(t)
	g := New(t.TempDir())
	a, err := g.CardImage(Card{Name: "Radio Ünï 1"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := g.CardImage(Card{Name: "Radio Ünï 1"})
	c, _ := g.CardImage(Card{Name: "Radio Ünï 1", Variant: 1})
	logo := filepath.Join(t.TempDir(), "logo.png")
	var png bytes.Buffer
	if err := pngenc.Encode(&png, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logo, png.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := g.CardImage(Card{Name: "Radio Ünï 1", LogoPath: logo})
	if err != nil {
		t.Fatalf("logo card: %v", err)
	}
	if _, err := g.CardImage(Card{Name: "Radio Ünï 1", LogoPath: "/nonexistent"}); err == nil {
		t.Fatal("missing logo rendered")
	}
	e, _ := g.CardImage(Card{Name: "Radio Ünï 1", Variant: 2})
	if a != b || a == c || a == d || a == e {
		t.Fatalf("keys: %s %s %s %s %s", a, b, c, d, e)
	}
	if m, _ := filepath.Glob(filepath.Join(filepath.Dir(a), "card-*.jpg")); len(m) != 4 {
		t.Fatalf("want 4 files (failed render must not leave one), got %v", m)
	}
	if fi, err := os.Stat(a); err != nil || fi.Size() == 0 {
		t.Fatal("empty card")
	}
}

// Cached slates in an older look must not be served after an upgrade.
func TestHashCoversDesign(t *testing.T) {
	const bare = "139d4d858ad8e881" // hashView of the same view before the branding
	if got := hashView("403", "Forbidden", "m", "c"); got == bare {
		t.Fatalf("cache key unchanged: %s", got)
	}
}
