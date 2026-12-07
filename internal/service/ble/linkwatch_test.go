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

package ble

import (
	"testing"
	"time"

	"argus-cyclist/internal/domain"
)

func TestLinkWatcherReportsWatchedAddressOnce(t *testing.T) {
	w := newLinkWatcher()
	fired := make(chan struct{}, 2)
	w.watch("aa:bb:cc:dd:ee:ff", func() { fired <- struct{}{} })

	// BlueZ paths use underscores and upper case; both must match the scan form.
	w.reportLost("AA_BB_CC_DD_EE_FF")
	w.reportLost("AA:BB:CC:DD:EE:FF")

	select {
	case <-fired:
	case <-time.After(time.Second):
		t.Fatal("watched address was not reported")
	}
	select {
	case <-fired:
		t.Fatal("the same drop was reported twice")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestLinkWatcherIgnoresUnwatchedAddress(t *testing.T) {
	w := newLinkWatcher()
	fired := make(chan struct{}, 1)
	w.watch("AA:BB:CC:DD:EE:FF", func() { fired <- struct{}{} })
	w.unwatch("AA:BB:CC:DD:EE:FF")

	w.reportLost("AA:BB:CC:DD:EE:FF")

	select {
	case <-fired:
		t.Fatal("an intentional disconnect was reported as a dropped link")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestOnLinkLostIgnoresStaleConnections(t *testing.T) {
	s := NewRealService().(*RealService)
	s.links = newLinkWatcher()
	called := false
	s.SetLinkHandler(func(domain.LinkDevice, domain.LinkState) { called = true })

	// No device attached (e.g. already disconnected by the user).
	s.onLinkLost(domain.LinkDeviceTrainer, "AA:BB:CC:DD:EE:FF")
	s.onLinkLost(domain.LinkDeviceHR, "AA:BB:CC:DD:EE:FF")

	if called {
		t.Fatal("link handler called for a device that is not connected")
	}
	if n := len(s.reconnectCancel); n != 0 {
		t.Fatalf("reconnect started for a stale connection (%d pending)", n)
	}
}

func TestSubscribeStatsWithoutDevices(t *testing.T) {
	s := NewRealService().(*RealService)
	if err := s.SubscribeStats(make(chan domain.Telemetry)); err == nil {
		t.Fatal("expected an error with no device connected")
	}

	// While a dropped device is reconnecting the session may still start.
	s.reconnectCancel[domain.LinkDeviceTrainer] = func() {}
	if err := s.SubscribeStats(make(chan domain.Telemetry)); err != nil {
		t.Fatalf("unexpected error while reconnecting: %v", err)
	}
}

func TestResetControlKeepsTargets(t *testing.T) {
	s := NewRealService().(*RealService)
	s.SetTrainerMode("ERG")
	s.SetPower(180)
	ctx := s.restartControl()
	s.isReady, s.isFEC = true, true

	s.resetControl()

	if ctx.Err() == nil {
		t.Fatal("control loop of the dropped connection was not stopped")
	}
	if s.isReady || s.isFEC || s.fecWriteChar != nil || s.trainerPointChar != nil {
		t.Fatal("handles of the dropped connection were kept")
	}
	if s.currentMode != "ERG" || s.targetPower != 180 {
		t.Fatalf("targets lost on reset: mode=%s power=%.0f", s.currentMode, s.targetPower)
	}
}
