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
	"fmt"
	"strings"

	"github.com/godbus/dbus/v5"
)

const bluezDeviceIface = "org.bluez.Device1"

// startOSLinkListener follows BlueZ "Connected" property changes on D-Bus.
// It uses a private system bus connection so its match rules cannot be
// removed by the ones tinygo/bluetooth adds and drops on the shared bus.
func startOSLinkListener(w *linkWatcher) {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		fmt.Println("[BLE] Link watcher disabled (no system bus):", err)
		return
	}
	if err := conn.AddMatchSignal(
		dbus.WithMatchInterface("org.freedesktop.DBus.Properties"),
		dbus.WithMatchMember("PropertiesChanged"),
		dbus.WithMatchArg(0, bluezDeviceIface),
	); err != nil {
		fmt.Println("[BLE] Link watcher disabled (match rule):", err)
		conn.Close()
		return
	}

	signals := make(chan *dbus.Signal, 16)
	conn.Signal(signals)

	go func() {
		for sig := range signals {
			if addr, ok := disconnectedAddr(sig); ok {
				fmt.Println("[BLE] Link lost reported by BlueZ:", addr)
				w.reportLost(addr)
			}
		}
	}()
}

// disconnectedAddr extracts the MAC address from a PropertiesChanged signal
// that sets org.bluez.Device1.Connected to false.
func disconnectedAddr(sig *dbus.Signal) (string, bool) {
	if sig == nil || len(sig.Body) < 2 {
		return "", false
	}
	if iface, ok := sig.Body[0].(string); !ok || iface != bluezDeviceIface {
		return "", false
	}
	changes, ok := sig.Body[1].(map[string]dbus.Variant)
	if !ok {
		return "", false
	}
	v, ok := changes["Connected"]
	if !ok {
		return "", false
	}
	if connected, ok := v.Value().(bool); !ok || connected {
		return "", false
	}
	return addrFromDevicePath(string(sig.Path))
}

// addrFromDevicePath turns "/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF" into
// "AA:BB:CC:DD:EE:FF", whatever the adapter name is.
func addrFromDevicePath(path string) (string, bool) {
	i := strings.LastIndex(path, "/dev_")
	if i < 0 {
		return "", false
	}
	mac := path[i+len("/dev_"):]
	if len(mac) != 17 || strings.Contains(mac, "/") {
		return "", false
	}
	return normalizeAddr(mac), true
}
