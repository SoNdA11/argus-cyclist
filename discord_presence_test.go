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

package main

import (
	"testing"
	"time"

	"argus-cyclist/internal/domain"
)

func TestBuildActivityStates(t *testing.T) {
	ride := domain.Telemetry{Power: 215, Speed: 32.4, TotalDistance: 12_430, HeartRate: 145, Elapsed: 600}
	start := time.Unix(1_700_000_000, 0)

	cases := []struct {
		name         string
		state        presenceState
		details      string
		statusLine   string
		smallImage   string
		timerVisible bool
	}{
		{"menu", presenceState{}, "In the menu", "", "", false},
		{"menu with trainer", presenceState{TrainerConnected: true}, "In the menu", "Ready to ride", assetTrainer, false},
		{"free ride on a route", presenceState{Recording: true, TrainerConnected: true, RouteName: "litoral_potiguar.gpx", Telemetry: ride},
			"Riding · litoral potiguar", "215 W · 32 km/h · 12.4 km · ♥ 145", assetTrainer, true},
		{"free ride without route", presenceState{Recording: true, Telemetry: domain.Telemetry{Power: -1}}, "Free ride", "0 W · 0 km/h · 0.0 km", "", true},
		{"workout", presenceState{Recording: true, InWorkout: true, WorkoutName: "Sweet Spot 3x10", Telemetry: ride},
			"Workout · Sweet Spot 3x10", "215 W · 32 km/h · 12.4 km · ♥ 145", "", true},
		{"event race", presenceState{Recording: true, RouteName: "Event: sprint150", Virtual: true, TrainerConnected: true, Telemetry: ride},
			"Event Mode · Sprint 150 m", "215 W · 32 km/h · 12.4 km · ♥ 145", assetSim, true},
		{"unknown event mode", presenceState{Recording: true, RouteName: "Event: newMode"}, "Event Mode · newMode", "0 W · 0 km/h · 0.0 km", "", true},
		{"paused", presenceState{Recording: true, Paused: true, RouteName: "a.gpx"}, "Riding · a", "Paused", "", false},
		{"cooldown", presenceState{Recording: true, Cooldown: true}, "Free ride", "Cooldown", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			act := buildActivity(tc.state, start)
			if act.Details != tc.details || act.State != tc.statusLine {
				t.Fatalf("got (%q, %q), want (%q, %q)", act.Details, act.State, tc.details, tc.statusLine)
			}
			if act.SmallImage != tc.smallImage {
				t.Fatalf("small image %q, want %q", act.SmallImage, tc.smallImage)
			}
			if timer := !act.Start.IsZero(); timer != tc.timerVisible {
				t.Fatalf("timer visible = %v, want %v", timer, tc.timerVisible)
			}
			if act.LargeImage != assetLogo || len(act.Buttons) != 1 {
				t.Fatalf("missing logo or button: %+v", act)
			}
		})
	}
}

func TestStableStart(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	riding := presenceState{Recording: true, Telemetry: domain.Telemetry{Elapsed: 100}}

	first := stableStart(time.Time{}, riding, now)
	if want := now.Add(-100 * time.Second); !first.Equal(want) {
		t.Fatalf("start = %v, want %v", first, want)
	}

	// Small drift between the sample and the clock keeps the published start.
	riding.Telemetry.Elapsed = 101.5
	if got := stableStart(first, riding, now.Add(3*time.Second)); !got.Equal(first) {
		t.Fatalf("start moved on a small drift: %v", got)
	}

	// After a 60 s pause, active time is 60 s behind the clock: the timer resumes.
	riding.Telemetry.Elapsed = 110
	got := stableStart(first, riding, now.Add(70*time.Second))
	if want := now.Add(-40 * time.Second); !got.Equal(want) {
		t.Fatalf("start after pause = %v, want %v", got, want)
	}

	if !stableStart(first, presenceState{Recording: true, Paused: true}, now).IsZero() {
		t.Fatal("paused session must hide the timer")
	}
}
