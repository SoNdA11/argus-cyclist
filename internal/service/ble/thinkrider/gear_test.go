// Argus Cyclist - Virtual Cycling Environment for interactive bicycling experiments.
// Copyright (C) 2026  Paulo Sérgio
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package thinkrider

import (
	"bytes"
	"testing"
)

func TestGearQuery(t *testing.T) {
	want := []byte{0xA5, 0x04, 0x17, 0xC0}
	if got := GearQuery(); !bytes.Equal(got, want) {
		t.Fatalf("GearQuery() = % x, want % x", got, want)
	}
}

func TestParseGear(t *testing.T) {
	tests := []struct {
		name string
		buf  []byte
		want Gear
		ok   bool
	}{
		// Frames captured live from an X2 Max (see thinkrider-gear/docs/captures).
		{"query reply", []byte{0xD9, 0x06, 0x17, 0x05, 0x01, 0xFC}, Gear{Current: 1, ShiftInterval: 5}, true},
		{"shift push", []byte{0xD9, 0x06, 0x17, 0x08, 0x05, 0x03}, Gear{Current: 5, ShiftInterval: 8}, true},
		{"checksum wraps", []byte{0xD9, 0x06, 0x17, 0x08, 0x02, 0x00}, Gear{Current: 2, ShiftInterval: 8}, true},
		{"bad checksum", []byte{0xD9, 0x06, 0x17, 0x08, 0x05, 0x04}, Gear{}, false},
		{"other command", []byte{0xD9, 0x05, 0x16, 0x01, 0xF5}, Gear{}, false},
		{"wrong header", []byte{0xA5, 0x06, 0x17, 0x08, 0x05, 0xCF}, Gear{}, false},
		{"too short", []byte{0xD9, 0x06, 0x17}, Gear{}, false},
		// Below gear 1 the shifter goes into lighter, negative gears.
		{"gear zero", []byte{0xD9, 0x06, 0x17, 0x08, 0x00, 0xFE}, Gear{Current: 0, ShiftInterval: 8}, true},
		{"negative gear", []byte{0xD9, 0x06, 0x17, 0x08, 0xFF, 0xFD}, Gear{Current: -1, ShiftInterval: 8}, true},
		{"negative gear -5", []byte{0xD9, 0x06, 0x17, 0x05, 0xFB, 0xF6}, Gear{Current: -5, ShiftInterval: 5}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ParseGear(tt.buf)
			if ok != tt.ok || got != tt.want {
				t.Fatalf("ParseGear(% x) = %+v, %v; want %+v, %v", tt.buf, got, ok, tt.want, tt.ok)
			}
		})
	}
}
