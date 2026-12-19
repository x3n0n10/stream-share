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
	picY, iconY, nameY := 120, 200, 520
	if flipped {
		picY, iconY, nameY = 240, 360, 60
	}
	font := fontFile()

	var parts []string
	if hasLogo {
		parts = append(parts, fmt.Sprintf(
			"[1]scale=360:360:force_original_aspect_ratio=decrease[l];[0][l]overlay=(W-w)/2:%d", picY))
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
