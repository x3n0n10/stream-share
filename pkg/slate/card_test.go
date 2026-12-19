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
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func nameYs(t *testing.T, f string) []int {
	t.Helper()
	var ys []int
	for _, m := range regexp.MustCompile(`fontsize=56:x=\(w-text_w\)/2:y=(\d+)`).FindAllStringSubmatch(f, -1) {
		y, _ := strconv.Atoi(m[1])
		ys = append(ys, y)
	}
	return ys
}

func TestCardFilterWrapsLongName(t *testing.T) {
	f := cardFilter(strings.Repeat("radio ", 12), false, false)
	if n := strings.Count(f, "fontsize=56"); n != 2 {
		t.Fatalf("want 2 name lines, got %d: %s", n, f)
	}
	if !strings.Contains(f, "...':fontcolor=white") {
		t.Fatalf("second line not ellipsised: %s", f)
	}
}

func TestCardFilterSanitizesName(t *testing.T) {
	f := cardFilter(`a'b:c%d\e`, false, false)
	i := strings.Index(f, "fontsize=160")
	name := f[strings.Index(f[i:], "drawtext=")+i:]
	text := name[strings.Index(name, "text='")+6 : strings.Index(name, "':fontcolor")]
	if strings.ContainsAny(text, `':%\`) {
		t.Fatalf("unsafe chars in name text %q", text)
	}
}

func TestCardFilterIconXorLogo(t *testing.T) {
	no, yes := cardFilter("X", false, false), cardFilter("X", true, false)
	if !strings.Contains(no, "((•))") || strings.Contains(no, "overlay") {
		t.Fatalf("no-logo filter wrong: %s", no)
	}
	tileColor := fmt.Sprintf("0x%06X", cardTileColor)
	pad := fmt.Sprintf("pad=iw+%d:ih+%d:%d:%d", 2*cardTilePad, 2*cardTilePad, cardTilePad, cardTilePad)
	if strings.Contains(no, tileColor) || !strings.Contains(yes, tileColor) || !strings.Contains(yes, pad) {
		t.Fatalf("tile only expected with a logo: %s / %s", no, yes)
	}
	if strings.Contains(yes, "((•))") || !strings.Contains(yes, "overlay") {
		t.Fatalf("logo filter wrong: %s", yes)
	}
}

func TestCardFilterFlipped(t *testing.T) {
	n, f := nameYs(t, cardFilter("X", true, false)), nameYs(t, cardFilter("X", true, true))
	if len(n) != 1 || len(f) != 1 || f[0] >= cardPicTopFlip || n[0] < cardPicTop+cardTileMax {
		t.Fatalf("name y normal=%v flipped=%v", n, f)
	}
	if !strings.Contains(cardFilter("X", true, true), fmt.Sprintf("overlay=(W-w)/2:%d", cardPicTopFlip)) {
		t.Fatal("flipped picture not below name")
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
	c, _ := g.CardImage(Card{Name: "Radio Ünï 1", Flipped: true})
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
	if a != b || a == c || a == d {
		t.Fatalf("keys: %s %s %s %s", a, b, c, d)
	}
	if m, _ := filepath.Glob(filepath.Join(filepath.Dir(a), "card-*.jpg")); len(m) != 3 {
		t.Fatalf("want 3 files (failed render must not leave one), got %v", m)
	}
	if fi, err := os.Stat(a); err != nil || fi.Size() == 0 {
		t.Fatal("empty card")
	}
}

// Existing cached clips must keep their names (vector from the old formula).
func TestHashViewStable(t *testing.T) {
	if got := hashView("403", "Forbidden", "m", "c"); got != "139d4d858ad8e881" {
		t.Fatalf("hashView changed: %s", got)
	}
}
