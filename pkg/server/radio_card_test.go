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

package server

import (
	"encoding/json"
	"testing"

	"github.com/lucasduport/stream-share/pkg/radiocard"
)

func TestRadioInfoFromCatalog(t *testing.T) {
	invalidateCatalogCache()
	t.Cleanup(invalidateCatalogCache)
	c := playerAPITestConfig("http://provider.invalid")
	var cat interface{}
	_ = json.Unmarshal([]byte(`[{"stream_id":1,"name":"Radio Example FM","stream_type":"radio_streams","stream_icon":"http://example.com/r.png"},`+
		`{"stream_id":2,"name":"Channel X","stream_type":"live"}]`), &cat)
	storeCachedCatalog(c.catalogKey("get_live_streams"), cat)
	for id, want := range map[string]radiocard.Info{
		"1": {Radio: true, Name: "Radio Example FM", LogoURL: "http://example.com/r.png"},
		"2": {Name: "Channel X"},
		"3": {},
	} {
		if got := c.radioInfo(id); got != want {
			t.Errorf("radioInfo(%s) = %+v, want %+v", id, got, want)
		}
	}
}
