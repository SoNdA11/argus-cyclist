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

// Package thinkrider decodes the vendor gear protocol of ThinkRider trainers
// (X2 Max + VS200 shifter). The trainer applies the shifts itself and keeps
// the current gear; this package only reads it.
//
// Frames travel on the vendor service 0xFD00:
//   - write  0xFD0A: a5 04 17 c0          (query the current gear)
//   - notify 0xFD09: d9 06 17 RR GG CS    (reply, also pushed on every shift)
//
// RR is the shift interval in percent, GG the gear as a signed byte and CS the
// low byte of the sum of the previous bytes. Gears below 1 are valid: the
// shifter keeps going past gear 1 into lighter, negative gears.
package thinkrider

const (
	// NotifyUUID16 is the characteristic that carries command replies.
	NotifyUUID16 uint16 = 0xFD09
	// WriteUUID16 is the characteristic that accepts "get" commands.
	WriteUUID16 uint16 = 0xFD0A

	requestHeader byte = 0xA5
	replyHeader   byte = 0xD9
	cmdGearRatio  byte = 0x17
)

// Gear is the gear state reported by the trainer.
type Gear struct {
	Current       int // signed gear: 1, 2, ... and 0, -1, ... below gear 1
	ShiftInterval int // resistance step between gears, in percent
}

// checksum returns the low byte of the sum of b.
func checksum(b []byte) byte {
	var sum byte
	for _, v := range b {
		sum += v
	}
	return sum
}

// GearQuery returns the read-only command that asks for the current gear.
func GearQuery() []byte {
	frame := []byte{requestHeader, 0x04, cmdGearRatio}
	return append(frame, checksum(frame))
}

// ParseGear decodes a 0xFD09 notification. It reports false for frames that
// are not a valid gear reply, since the same characteristic carries replies
// to other commands.
func ParseGear(buf []byte) (Gear, bool) {
	if len(buf) < 6 || buf[0] != replyHeader || buf[2] != cmdGearRatio {
		return Gear{}, false
	}
	if checksum(buf[:5]) != buf[5] {
		return Gear{}, false
	}
	return Gear{Current: int(int8(buf[4])), ShiftInterval: int(buf[3])}, true
}
