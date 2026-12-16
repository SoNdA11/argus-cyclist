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

package domain

import "time"

// TrainerService defines how the software communicates with the smart trainer.
// Decoupled: It doesn't matter if it's BLE, ANT+, or Simulation.
type TrainerService interface {
	// ConnectTrainer connects ONLY to the Smart Trainer (FTMS/Cycling Power)
	ConnectTrainer(macAddress string, onStatus func(string, string)) error

	// ConnectHR connects ONLY to the Heart Rate Monitor
	ConnectHR(macAddress string, onStatus func(string, string)) error

	// Disconnect only the HR at the hardware level
	DisconnectHR()

	// SubscribeStats starts reading data from connected devices
	SubscribeStats(dataChan chan Telemetry) error

	// UnsubscribeStats stops the telemetry data flow without disconnecting hardware.
	UnsubscribeStats()

	// SetGrade sends the slope/grade to the trainer (if connected)
	SetGrade(grade float64) error

	// SetPower sends the target power (ERG mode) to the trainer
	SetPower(watts float64) error

	// SetTrainerMode switches between "SIM" and "ERG"
	SetTrainerMode(mode string)

	// Disconnect disconnects everything
	Disconnect()
}

// LinkDevice identifies which sensor a link event refers to.
type LinkDevice string

const (
	LinkDeviceTrainer LinkDevice = "trainer"
	LinkDeviceHR      LinkDevice = "hr"
)

// LinkState is a transition of a sensor's radio link that the app did not request.
type LinkState string

const (
	// LinkLost means the device dropped the connection; a reconnect is in progress.
	LinkLost LinkState = "lost"
	// LinkRestored means the device is connected and streaming again.
	LinkRestored LinkState = "restored"
)

// LinkMonitor is implemented by trainer services that detect dropped links and
// reconnect on their own. The handler may be called from any goroutine.
type LinkMonitor interface {
	SetLinkHandler(handler func(device LinkDevice, state LinkState))
}

// TrainerGear is the shifter gear reported by trainers that shift on their own
// (e.g. ThinkRider X2 Max + VS200).
type TrainerGear struct {
	Current       int `json:"gear"`           // signed: may be 0 or negative below gear 1
	ShiftInterval int `json:"shift_interval"` // resistance step between gears (%)
}

// GearReporter is implemented by trainer services that can read the gear of a
// trainer with its own shifter. The handler is called on connect and on every
// shift, from any goroutine. Trainers without a shifter never call it.
type GearReporter interface {
	SetGearHandler(handler func(TrainerGear))
}

// GPXService defines how to load and process routes.
type GPXService interface {
	LoadAndProcess(filepath string) ([]RoutePoint, error)
	GetPointAtDistance(totalDistance float64) RoutePoint
}

// FitService defines how to export the activity to Strava.
type FitService interface {
	StartSession(startTime time.Time)
	AddRecord(t Telemetry)
	Save(filepath string) error
}

// SecurityService (Argus Framework)
// On Windows/Mac, this will be a "dummy". On Linux, it will be the real implementation.
type SecurityService interface {
	MonitorConnection()
	GetStatus() string
}