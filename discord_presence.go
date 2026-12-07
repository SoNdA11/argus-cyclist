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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"argus-cyclist/internal/domain"
	"argus-cyclist/internal/service/discord"
)

// discordClientID is the public application id of "Argus Cyclist" in the
// Discord Developer Portal. ARGUS_DISCORD_CLIENT_ID overrides it (forks).
const discordClientID = "1579454297664520192"

const (
	projectURL = "https://github.com/SoNdA11/argus-cyclist"
	// presenceRefresh is how often the activity is rebuilt from the app state.
	// The discord package coalesces and rate limits what actually gets sent.
	presenceRefresh = 2 * time.Second
	// presenceStartTolerance keeps the elapsed timer steady: a new start time is
	// only published when it drifts more than this (e.g. after a pause).
	presenceStartTolerance = 5 * time.Second
)

// Art asset keys uploaded in the Developer Portal (Rich Presence > Art Assets).
const (
	assetLogo    = "logo"
	assetTrainer = "trainer"
	assetSim     = "sim"
)

// eventModeNames are the display names of the event mode ids.
var eventModeNames = map[string]string{
	"sprint150": "Sprint 150 m",
	"climb150":  "Climb 150 m",
	"timeTrial": "Zone Challenge",
}

func newPresence() *discord.Presence {
	id := os.Getenv("ARGUS_DISCORD_CLIENT_ID")
	if id == "" {
		id = discordClientID
	}
	return discord.New(id)
}

// SetDiscordPresence turns the Discord Rich Presence on or off (opt-in, the
// choice is persisted by the frontend) and returns the resulting status.
func (a *App) SetDiscordPresence(on bool) string {
	a.presenceOnce.Do(func() {
		a.presence.OnStatus(func(s discord.Status) {
			a.emitEvent("discord_presence_status", string(s))
		})
		go a.runPresenceUpdates()
	})
	a.presence.SetEnabled(on)
	return string(a.presence.Status())
}

// GetDiscordPresenceStatus returns "off", "waiting" or "connected".
func (a *App) GetDiscordPresenceStatus() string {
	return string(a.presence.Status())
}

// runPresenceUpdates rebuilds the activity from the app state until shutdown.
func (a *App) runPresenceUpdates() {
	ticker := time.NewTicker(presenceRefresh)
	defer ticker.Stop()
	var start time.Time
	for {
		select {
		case <-a.presenceStop:
			return
		case now := <-ticker.C:
			if !a.presence.Enabled() {
				continue
			}
			snap := a.presenceSnapshot()
			start = stableStart(start, snap, now)
			a.presence.SetActivity(buildActivity(snap, start))
		}
	}
}

// presenceState is the part of the app state the activity is built from.
type presenceState struct {
	Recording        bool
	Paused           bool
	Cooldown         bool
	TrainerConnected bool
	Virtual          bool
	RouteName        string
	WorkoutName      string
	InWorkout        bool
	Telemetry        domain.Telemetry // Latest sample of the session
}

func (a *App) presenceSnapshot() presenceState {
	s := presenceState{
		Recording:        a.isRecording,
		Paused:           a.isPaused,
		Cooldown:         a.isCooldown,
		TrainerConnected: a.isTrainerConnected,
		Virtual:          a.isVirtualTrainer,
		RouteName:        a.currentRouteName,
		InWorkout:        a.isInWorkout,
	}
	if wo := a.activeWorkout; wo != nil {
		s.WorkoutName = wo.Metadata.Name
	}
	if t := a.presenceTelemetry.Load(); t != nil {
		s.Telemetry = *t
	}
	return s
}

// stableStart returns the session start to publish (zero when the timer must
// be hidden), keeping the previous one while it is close enough.
func stableStart(prev time.Time, s presenceState, now time.Time) time.Time {
	if !s.Recording || s.Paused || s.Cooldown {
		return time.Time{}
	}
	// Active time only: after a pause the timer resumes where it stopped.
	start := now.Add(-time.Duration(s.Telemetry.Elapsed * float64(time.Second)))
	if !prev.IsZero() {
		if d := start.Sub(prev); d > -presenceStartTolerance && d < presenceStartTolerance {
			return prev
		}
	}
	return start
}

// buildActivity turns the app state into what the Discord profile shows.
func buildActivity(s presenceState, start time.Time) *discord.Activity {
	act := &discord.Activity{
		LargeImage: assetLogo,
		LargeText:  "Argus Cyclist",
		Buttons:    []discord.Button{{Label: "View on GitHub", URL: projectURL}},
	}
	if s.TrainerConnected {
		if s.Virtual {
			act.SmallImage, act.SmallText = assetSim, "Simulator"
		} else {
			act.SmallImage, act.SmallText = assetTrainer, "Smart trainer"
		}
	}

	if !s.Recording {
		act.Details = "In the menu"
		if s.TrainerConnected {
			act.State = "Ready to ride"
		}
		return act
	}

	act.Details = sessionTitle(s)
	switch {
	case s.Cooldown:
		act.State = "Cooldown"
	case s.Paused:
		act.State = "Paused"
	default:
		act.State = liveStats(s.Telemetry)
		act.Start = start
	}
	return act
}

// sessionTitle names what the rider is doing, e.g. "Riding · Litoral".
func sessionTitle(s presenceState) string {
	if s.InWorkout {
		if s.WorkoutName != "" {
			return "Workout · " + s.WorkoutName
		}
		return "Structured workout"
	}
	route := s.RouteName
	if mode, ok := strings.CutPrefix(route, "Event: "); ok {
		if name, known := eventModeNames[mode]; known {
			mode = name
		}
		return "Event Mode · " + mode
	}
	if route == "KOM Event Segment" {
		return "Event Mode · KOM"
	}
	if name := routeDisplayName(route); name != "" {
		return "Riding · " + name
	}
	return "Free ride"
}

// routeDisplayName turns "litoral_potiguar.gpx" into "litoral potiguar".
func routeDisplayName(route string) string {
	name := strings.TrimSuffix(route, filepath.Ext(route))
	name = strings.NewReplacer("_", " ", "-", " ").Replace(name)
	return strings.Join(strings.Fields(name), " ")
}

// liveStats formats "215 W · 32 km/h · 12.4 km · ♥ 145".
func liveStats(t domain.Telemetry) string {
	parts := []string{
		fmt.Sprintf("%d W", max(t.Power, 0)),
		fmt.Sprintf("%.0f km/h", t.Speed),
		fmt.Sprintf("%.1f km", t.TotalDistance/1000),
	}
	if t.HeartRate > 0 {
		parts = append(parts, fmt.Sprintf("♥ %d", t.HeartRate))
	}
	return strings.Join(parts, " · ")
}
