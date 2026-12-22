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
	"strings"
)

const (
	cardNameWidth = 32
	cardNameLines = 2

	// Logo tile: a light square behind the logo so dark/transparent logos stay
	// readable on the dark card. The logo fits cardLogoMax, plus padding each side.
	cardTileColor  = 0xD0D0D0
	cardTilePad    = 24
	cardLogoMax    = 360
	cardTileMax    = cardLogoMax + 2*cardTilePad // 408
	cardPicTop     = 70                          // tile top, normal layout
	cardPicTopFlip = 250                         // tile top, flipped layout
)

// Card is a 1280x720 still shown for an audio-only (radio) stream.
type Card struct {
	Name     string
	LogoPath string // "" = generic icon
	Flipped  bool   // name on top, picture below; swapped periodically against burn-in
}

// CardImage returns the path of a cached JPEG for c, rendering it once per
// content key. Logo files are content-named, so the path alone keys the logo.
func (g *Generator) CardImage(c Card) (string, error) {
	name := sanitize(c.Name)
	f := ""
	if c.Flipped {
		f = "flipped"
	}
	key := "card-" + hashParts("card", name, c.LogoPath, f)
	return g.cached(key, ".jpg", func(out string) error {
		args := []string{"-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "color=c=0x101010:s=1280x720"}
		if c.LogoPath != "" {
			args = append(args, "-i", c.LogoPath)
		}
		args = append(args, "-filter_complex", cardFilter(name, c.LogoPath != "", c.Flipped),
			"-frames:v", "1", "-q:v", "3", out)
		return runFFmpeg(args)
	})
}

// cardFilter builds the filter_complex graph. The name is sanitized here, the
// only place it becomes filter syntax (sanitize is idempotent).
func cardFilter(name string, hasLogo, flipped bool) string {
	// picY is the tile's top (tile is at most cardTileMax tall).
	picY, iconY, nameY := cardPicTop, 200, 520
	if flipped {
		picY, iconY, nameY = cardPicTopFlip, 360, 60
	}
	font := fontFile()

	var parts []string
	if hasLogo {
		// Logo on a light tile so dark/transparent logos stay readable: fill a copy
		// of the scaled logo with the tile colour, pad it, then composite the logo
		// (alpha-aware) on top so transparent pixels show the tile.
		parts = append(parts, fmt.Sprintf(
			"[1]scale=%[1]d:%[1]d:force_original_aspect_ratio=decrease,format=rgba,split[a][b];"+
				"[a]lutrgb=r=%[2]d:g=%[2]d:b=%[2]d:a=255,pad=iw+%[3]d:ih+%[3]d:%[4]d:%[4]d:color=0x%06[5]X[t];"+
				"[t][b]overlay=%[4]d:%[4]d:format=auto[tile];[0][tile]overlay=(W-w)/2:%[6]d",
			cardLogoMax, cardTileColor&0xFF, 2*cardTilePad, cardTilePad, cardTileColor, picY))
	} else {
		parts = append(parts, fmt.Sprintf(
			"[0]drawtext=fontfile=%s:text='((•))':fontcolor=0x888888:fontsize=160:x=(w-text_w)/2:y=%d", font, iconY))
	}
	for _, l := range wrap(sanitize(name), cardNameWidth, cardNameLines) {
		parts = append(parts, fmt.Sprintf(
			"drawtext=fontfile=%s:text='%s':fontcolor=white:fontsize=56:x=(w-text_w)/2:y=%d", font, l, nameY))
		nameY += 70
	}
	return strings.Join(parts, ",")
}
