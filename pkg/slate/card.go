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
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	cardNameWidth = 632 // pixels, next to the picture
	cardNameLines = 3

	cardLogoMax = 360 // the logo is centred in the 408 px tile
)

// cardVariants is how many cached versions a card has.
const cardVariants = 16

// Card is a 1280x720 still shown for an audio-only (radio) stream.
type Card struct {
	Name     string
	LogoPath string // "" = generic icon
	// Variant picks one of a fixed number of cached versions, wrapping around.
	// Odd ones are mirrored (picture left, name right) and each has its own
	// random background, so stepping through them guards against burn-in.
	Variant int
}

func (c Card) flipped() bool { return c.Variant%2 == 1 }

// CardImage returns the path of a cached JPEG for c, rendering it once per
// content key. Logo files are content-named, so the path alone keys the logo.
func (g *Generator) CardImage(c Card) (string, error) {
	name := sanitize(c.Name)
	c.Variant %= cardVariants
	key := "card-" + hashParts("card", name, c.LogoPath, strconv.Itoa(c.Variant))
	return g.cached(key, ".jpg", func(out string) error {
		args := append([]string{"-hide_banner", "-loglevel", "error", "-y"}, backgroundInputs...)
		if c.LogoPath != "" {
			// Absolute, because ffmpeg runs inside the cache dir.
			logo, err := filepath.Abs(c.LogoPath)
			if err != nil {
				return err
			}
			args = append(args, "-i", "tile.png", "-i", logo)
		} else {
			args = append(args, "-i", "tile-radio.png")
		}
		args = append(args, "-filter_complex", cardFilter(name, c.LogoPath != "", c.flipped()),
			"-frames:v", "1", "-q:v", "2", out)
		return g.runFFmpeg(args)
	})
}

// cardFilter builds the filter_complex graph. Inputs: those of
// background, the tile, and the logo if there is one. The name is sanitized here, the only place it becomes
// filter syntax (sanitize is idempotent).
func cardFilter(name string, hasLogo, flipped bool) string {
	tileX, nameX := "W-w-80", textX
	if flipped {
		tileX, nameX = "80", flippedTextX
	}

	graph, tile := background(flipped)+"[back];", "[3]"
	if hasLogo {
		graph += fmt.Sprintf("[4]scale=%[1]d:%[1]d:force_original_aspect_ratio=decrease,format=rgba[logo];"+
			"[3][logo]overlay=(W-w)/2:(H-h)/2:format=auto[tile];", cardLogoMax)
		tile = "[tile]"
	}
	graph += fmt.Sprintf("[back]%soverlay=%s:(H-h)/2:format=auto", tile, tileX)

	b := layout(sanitize(name), fontDisplay, colorText, cardNameWidth, cardNameLines, 104, 84, 68, 56)
	return strings.Join(append([]string{graph}, b.draw(nameX, 360-b.height()/2)...), ",")
}
