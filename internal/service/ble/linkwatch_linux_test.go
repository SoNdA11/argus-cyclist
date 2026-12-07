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

//go:build linux

package ble

import (
	"testing"

	"github.com/godbus/dbus/v5"
)

func TestDisconnectedAddr(t *testing.T) {
	signal := func(path string, iface string, changes map[string]dbus.Variant) *dbus.Signal {
		return &dbus.Signal{Path: dbus.ObjectPath(path), Body: []interface{}{iface, changes, []string{}}}
	}
	const devPath = "/org/bluez/hci1/dev_AA_BB_CC_DD_EE_01"

	cases := []struct {
		name   string
		sig    *dbus.Signal
		want   string
		wantOK bool
	}{
		{"disconnected", signal(devPath, bluezDeviceIface, map[string]dbus.Variant{"Connected": dbus.MakeVariant(false)}), "AA:BB:CC:DD:EE:01", true},
		{"connected", signal(devPath, bluezDeviceIface, map[string]dbus.Variant{"Connected": dbus.MakeVariant(true)}), "", false},
		{"other property", signal(devPath, bluezDeviceIface, map[string]dbus.Variant{"RSSI": dbus.MakeVariant(int16(-60))}), "", false},
		{"other interface", signal(devPath, "org.bluez.GattCharacteristic1", map[string]dbus.Variant{"Connected": dbus.MakeVariant(false)}), "", false},
		{"characteristic path", signal(devPath+"/service000c/char000d", bluezDeviceIface, map[string]dbus.Variant{"Connected": dbus.MakeVariant(false)}), "", false},
		{"empty body", &dbus.Signal{Path: devPath}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := disconnectedAddr(tc.sig)
			if got != tc.want || ok != tc.wantOK {
				t.Fatalf("got (%q, %v), want (%q, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
