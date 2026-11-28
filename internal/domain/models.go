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

// RoutePoint represents a specific point on the map/GPX.
// The backend pre-calculates the Grade (slope) between points to facilitate simulation.
type RoutePoint struct {
	Latitude  float64 `json:"lat"`       // Latitude coordinate
	Longitude float64 `json:"lon"`       // Longitude coordinate
	Elevation float64 `json:"elevation"` // Elevation in meters
	Distance  float64 `json:"distance"`  // Accumulated distance from the start (in meters)
	Grade     float64 `json:"grade"`     // Grade in % (e.g., 5.2 for 5.2%)
}

// Telemetry represents the real-time cyclist and trainer state.
// This data is generated every second and sent to:
// - The Frontend (Wails)
// - The .FIT activity file
type Telemetry struct {
	Timestamp     time.Time `json:"timestamp"`      // Time of the telemetry sample
	Power         int16     `json:"power"`          // Power output in watts
	Cadence       uint8     `json:"cadence"`        // Cadence in RPM
	HeartRate     uint8     `json:"heart_rate"`     // Heart rate in BPM
	Speed         float64   `json:"speed"`          // Virtual speed in km/h
	TotalDistance float64   `json:"total_dist"`     // Total distance traveled (meters)
	CurrentGrade  float64   `json:"grade"`          // Current Grade (%)
	Latitude      float64   `json:"lat"`            // Current latitude
	Longitude     float64   `json:"lon"`            // Current longitude
	Altitude      float64   `json:"alt"`            //Current altitude in meters
	ElevationGain float64   `json:"elevation_gain"` //Cumulative elevation gain
	RiderWeight   float64   `json:"rider_weight"`   // Rider weight in kg
	// Elapsed is the session's active time (s) at this sample: the same clock that
	// integrates TotalDistance, so race finishes can be interpolated precisely.
	Elapsed float64 `json:"elapsed"`
}

// AppState represents the global state of the application.
// It is shared with the frontend to control UI behavior.
type AppState struct {
	IsConnected    bool   `json:"is_connected"`    // Trainer connection status
	TrainerName    string `json:"trainer_name"`    // Connected trainer name
	IsRecording    bool   `json:"is_recording"`    // Activity recording status
	SecurityStatus string `json:"security_status"` // "STANDBY", "MONITORING", "ALERT"
}

// ===============
// DATABASE MODELS
// ===============

// UserProfile stores the cyclist's physical data and preferences.
type UserProfile struct {
	ID         uint    `json:"id" gorm:"primaryKey"`
	Name       string  `json:"name"`        // Rider name
	Photo      string  `json:"photo"`       // Photo (Base64)
	Weight     float64 `json:"weight"`      // Rider weight (kg)
	BikeWeight float64 `json:"bike_weight"` // Bike weight (kg)
	FTP        int     `json:"ftp"`         // Functional Threshold Power
	MaxHR      int     `json:"max_hr"`
	Theme      string  `json:"theme"`      // "dark", "light", etc.
	Units      string  `json:"units"`      // "metric", "imperial"
	LTHR       int     `json:"lthr"`       // Lactate Threshold Heart Rate (bpm)
	RestingHR  int     `json:"resting_hr"` // Resting Heart Rate for TRIMP

	Level      int   `json:"level"`
	CurrentXP  int64 `json:"current_xp"`
	TotalCoins int   `json:"total_coins"`
	
	AIModel string `json:"ai_model" gorm:"size:50"`
	
	CurrentStreak   int       `json:"current_streak"`
	LastWorkoutDate time.Time `json:"last_workout_date"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	StravaAccessToken  string `json:"strava_access_token"`
	StravaRefreshToken string `json:"strava_refresh_token"`
	StravaExpiresAt    int64  `json:"strava_expires_at"`

	IntervalsAthleteID string `json:"intervals_athlete_id"`
	IntervalsAPIKey    string `json:"intervals_api_key"`
}

// UserBadge represents an achievement unlocked by the user.
type UserBadge struct {
	ID         uint      `json:"id" gorm:"primaryKey"`
	BadgeType  string    `json:"badge_type"` // e.g., "distance", "elevation", "time"
	Tier       int       `json:"tier"`       // e.g., 250, 500, 1000
	Name       string    `json:"name"`
	AchievedAt time.Time `json:"achieved_at"`
}

// CustomGoal represents a user-defined goal.
type CustomGoal struct {
	ID              uint      `json:"id" gorm:"primaryKey"`
	Metric          string    `json:"metric"` // "distance", "time", "elevation"
	TargetValue     float64   `json:"target_value"`
	CurrentProgress float64   `json:"current_progress"`
	Deadline        time.Time `json:"deadline"`
	Status          string    `json:"status"` // "active", "completed", "failed"
	CreatedAt       time.Time `json:"created_at"`
	CompletedAt     *time.Time `json:"completed_at"`
}

// Activity represents a completed training session.
type Activity struct {
	ID                uint           `json:"id" gorm:"primaryKey"`
	RouteName         string         `json:"route_name"`      // Name of the GPX route
	Filename          string         `json:"filename"`        // Generated .FIT filename
	TotalDistance     float64        `json:"total_distance"`  // Total distance (meters)
	TotalElevation    float64        `json:"total_elevation"` // Elevation gain (meters)
	AvgPower          int            `json:"avg_power"`       // Average power (watts)
	AvgSpeed          float64        `json:"avg_speed"`       // Average speed (km/h)
	Duration          int64          `json:"duration"`        // Duration in seconds
	Calories          int            `json:"calories"`        // Estimated calories burned
	NormalizedPower   int            `json:"normalized_power"`
	TSS               float64        `json:"tss"`
	TRIMP             int            `json:"trimp"` // Training Impulse
	AerobicDecoupling float64        `json:"aerobic_decoupling"`
	AvgHR             int            `json:"avg_hr"` // Average Heart Rate
	MaxHR             int            `json:"max_hr"` // Max Heart Rate reached
	IntensityFactor   float64        `json:"intensity_factor"`
	ElevationGain     float64        `json:"elevation_gain"`
	CreatedAt         time.Time      `json:"created_at"` // Activity date
	TimeInHRZones     map[string]int `json:"time_in_hr_zones" gorm:"serializer:json"`
	UploadedToStrava  bool           `json:"uploaded_to_strava"`
	UploadedToIntervals bool         `json:"uploaded_to_intervals"`
	PeakHR            int            `json:"peak_hr"`
	HRR1              int            `json:"hrr_1"`
	HRR2              int            `json:"hrr_2"`
}

// EventRecord represents a leaderboard entry for Event Mode.
// Kept separate from the standard Activity model to maintain isolation.
type EventRecord struct {
	ID               uint      `json:"id" gorm:"primaryKey"`
	RiderName        string    `json:"rider_name"`
	EventMode        string    `json:"event_mode"` // "sprint150", "climb150", "timeTrial" (legacy: "sprint", "kom", "tt1k", "sprint200", "climb400")
	Score            float64   `json:"score"`      // Seconds (distance races), points, or legacy watts/meters
	Status           string    `json:"status"`     // "success", "failed"
	CreatedAt        time.Time `json:"created_at"`
	Filename         string    `json:"filename"`           // Path to the .fit file
	Duration         int       `json:"duration"`           // Duration in seconds
	UploadedToStrava bool      `json:"uploaded_to_strava"` // Sync status
	// Weight is the rider weight (kg) used by the physics during the attempt.
	Weight float64 `json:"weight"`
	// IsSimulated marks attempts ridden on the simulator: kept in the history,
	// excluded from the public ranking.
	IsSimulated bool `json:"is_simulated"`
	// Ghost is the elapsed time (s) at every GhostStep meters of a distance race,
	// as a JSON array, used to replay the attempt as a ghost.
	Ghost string `json:"ghost"`
}

// GhostStep is the distance (m) between consecutive samples of EventRecord.Ghost.
const GhostStep = 5.0

// SyncQueue represents a pending or failed upload to Strava.
type SyncQueue struct {
	ID           uint      `json:"id" gorm:"primaryKey"`
	RecordID     uint      `json:"record_id"` // ID of the EventRecord or Activity
	Type         string    `json:"type"`      // "event" or "activity"
	Filename     string    `json:"filename"`  // Path to the .fit file
	ActivityName string    `json:"activity_name"` // e.g. "Argus Challenge: Sprint - 1200 W"
	Description  string    `json:"description"`
	Status       string    `json:"status"`    // "pending", "failed"
	RetryCount   int       `json:"retry_count"`
	LastError    string    `json:"last_error"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// BikeComponent represents a bike part with wear tracking.
type BikeComponent struct {
	ID                uint      `json:"id" gorm:"primaryKey"`
	ComponentType     string    `json:"component_type"`
	Brand             string    `json:"brand"`
	Model             string    `json:"model"`
	InstallDate       string    `json:"install_date"`
	ExpectedLifespanKm float64  `json:"expected_lifespan_km"`
	CurrentUsageKm    float64   `json:"current_usage_km"`
	WearPercent       float64   `json:"wear_percent"`
	Status            string    `json:"status"` // "active", "archived"
	Notes             string    `json:"notes"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	ReplacedAt        *time.Time `json:"replaced_at"`
}

// ComponentReplacement records a replacement event in the component's history.
type ComponentReplacement struct {
	ID             uint      `json:"id" gorm:"primaryKey"`
	ComponentID    uint      `json:"component_id" gorm:"index"`
	ReplacedAt     time.Time `json:"replaced_at"`
	Reason         string    `json:"reason"`
	UsageAtReplace float64   `json:"usage_at_replace"`
	Notes          string    `json:"notes"`
}

// Component types constants.
const (
	CompChain             = "Chain"
	CompCassette          = "Cassette / Freehub"
	CompChainrings        = "Chainrings"
	CompBottomBracket     = "Bottom bracket"
	CompJockeyWheels      = "Jockey wheels"
	CompTrainerTires      = "Trainer tires"
	CompPedals            = "Pedals"
	CompHandlebarsStem    = "Handlebars / Stem"
	CompSaddleSeatpost    = "Saddle / Seatpost"
	CompShiftCables       = "Shift cables & housing"
	CompDerailleurs       = "Derailleurs"
	CompHandlebarTape     = "Handlebar tape / Grips"
)

// BLEDevice represents a Bluetooth device found during the scan.
type BLEDevice struct {
	Name    string `json:"name"`
	Address string `json:"address"` //MAC address
}