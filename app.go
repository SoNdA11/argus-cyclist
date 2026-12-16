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
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	stdruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"argus-cyclist/internal/domain"
	"argus-cyclist/internal/service/ai"
	"argus-cyclist/internal/service/ble"
	"argus-cyclist/internal/service/discord"
	"argus-cyclist/internal/service/fit"
	"argus-cyclist/internal/service/gpx"
	"argus-cyclist/internal/service/intervals"
	"argus-cyclist/internal/service/recovery"
	"argus-cyclist/internal/service/sim"
	"argus-cyclist/internal/service/strava"
	"argus-cyclist/internal/service/workout"
	"argus-cyclist/internal/usecase"

	"github.com/joho/godotenv"
	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// App is the main application struct exposed to Wails.
// It orchestrates services, session lifecycle, and runtime events.
type App struct {
	ctx                    context.Context
	gpxService             *gpx.Service
	fitService             *fit.Service
	physicsEngine          *sim.Engine
	trainerService         domain.TrainerService
	storageService         *usecase.StorageFacade
	workoutService         *workout.Service
	activeWorkout          *domain.ActiveWorkout
	workoutIntensity       float64
	workoutStartTimeOffset float64
	currentDirectGrade     float64

	workoutStartTime time.Time
	isInWorkout      bool

	isRecording bool
	isPaused    bool

	// recoveryService snapshots the in-progress session to disk so it can
	// still be finalized after a crash or an unexpected shutdown.
	recoveryService *recovery.Store

	isTrainerConnected bool
	isHRConnected      bool
	isVirtualTrainer   bool
	// trainerReconnecting/hrReconnecting are set while the BLE service is
	// restoring a link the device dropped; the device still counts as connected.
	trainerReconnecting atomic.Bool
	hrReconnecting      atomic.Bool
	currentDist         float64
	currentSpeed        float64 // m/s, integrated with inertia by physicsEngine.Step
	// fairMode is the operator lock for public events: the simulator and its
	// power override are disabled, so every result comes from a real trainer.
	fairMode bool
	// eventRiderWeight is the visitor's weight for the next event race (0 = use the
	// profile). Applied when the session starts, so a profile reload in between
	// cannot change it; cleared when the session ends.
	eventRiderWeight float64
	telemetryChan    chan domain.Telemetry
	cancelSim        context.CancelFunc

	// Session metadata
	currentRouteName  string    // Selected GPX route name
	sessionStart      time.Time // Session start time (for duration calculation)
	sessionActiveTime float64
	sessionPowerSum   uint64 // Sum of power samples (for average power)
	sessionTicks      int    // Number of power samples
	sessionPowerData  []int
	sessionHRData     []int // Array to store HR history second-by-second
	// sessionSampler turns ~3 Hz BLE notifications into the 1 Hz series that
	// sessionPowerData/sessionHRData must hold for the metrics.
	sessionSampler       fit.SecondResampler
	simPower             int16
	sessionElevationGain float64
	lastAltitude         float64
	isCooldown           bool
	cooldownStart        time.Time
	peakHR               int
	hrAt1Min             int
	hrAt2Min             int

	// presence mirrors the session on the user's Discord profile (opt-in).
	presence     *discord.Presence
	presenceOnce sync.Once
	presenceStop chan struct{}
	// presenceTelemetry is the latest session sample, read by the presence loop.
	presenceTelemetry atomic.Pointer[domain.Telemetry]

	aiService *ai.Service
}

type ExportPoint struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
	Ele float64 `json:"ele"`
}

type GamificationResult struct {
	TimeXP         int64               `json:"time_xp"`
	DistanceXP     int64               `json:"distance_xp"`
	ElevationXP    int64               `json:"elevation_xp"`
	StreakBonusXP  int64               `json:"streak_bonus_xp"`
	TotalXPEarned  int64               `json:"total_xp_earned"`
	NewLevel       int                 `json:"new_level"`
	NewXP          int64               `json:"new_xp"`        // cumulative XP after the session
	LevelXP        int64               `json:"level_xp"`      // XP at which the new level starts
	NextLevelXP    int64               `json:"next_level_xp"` // XP needed for the next level
	LevelUp        bool                `json:"level_up"`
	BadgesUnlocked []domain.UserBadge  `json:"badges_unlocked"`
	GoalsCompleted []domain.CustomGoal `json:"goals_completed"`
}

type SessionSummary struct {
	Activity     domain.Activity    `json:"activity"`
	Zones        fit.TimeInZones    `json:"zones"`
	NewFTP       int                `json:"new_ftp"`
	NewMaxHR     int                `json:"new_max_hr"`
	Gamification GamificationResult `json:"gamification"`
}

// ActivityDetails contains the time-series data for the charts
type ActivityDetails struct {
	Power     []int     `json:"power"`
	HeartRate []int     `json:"hr"`
	Cadence   []int     `json:"cadence"`
	Distance  []float64 `json:"distance"`
}

// DecouplingRecord represents a historical point for cardiovascular drift
type DecouplingRecord struct {
	Date       string  `json:"date"`
	Decoupling float64 `json:"decoupling"`
}

// CareerDashboard groups the data required for the Career tab
type CareerDashboard struct {
	PMC        []fit.PMCDay       `json:"pmc"`
	Decoupling []DecouplingRecord `json:"decoupling"` // Replaces MMP
}

// NewApp initializes all core services and dependencies.
func NewApp() *App {
	// Initialize persistent storage via UseCase Facade
	store := usecase.NewStorageFacade()

	// Provide default fallback weights since the profile is loaded later
	defaultRiderWeight := 75.0
	defaultBikeWeight := 9.0

	return &App{
		gpxService:      gpx.NewService(),
		fitService:      fit.NewService(),
		physicsEngine:   sim.NewEngine(defaultRiderWeight, defaultBikeWeight),
		trainerService:  ble.NewRealService(),
		workoutService:  workout.NewService(),
		aiService:       ai.NewService(),
		recoveryService: recovery.NewStore(filepath.Join("workouts", ".recovery")),

		storageService: store,
		telemetryChan:  make(chan domain.Telemetry),
		presence:       newPresence(),
		presenceStop:   make(chan struct{}),
	}
}

// Startup is called by Wails when the app starts.
func (a *App) Startup(ctx context.Context) {
	a.ctx = ctx
}

// emitEvent is a nil-safe wrapper around runtime.EventsEmit so the
// application (and its tests) can call it without a Wails context.
func (a *App) emitEvent(name string, data ...interface{}) {
	if a.ctx == nil {
		return
	}
	runtime.EventsEmit(a.ctx, name, data...)
}

// Shutdown is called by Wails when the app is closing.
func (a *App) Shutdown(ctx context.Context) {
	// Clear the Discord activity so the profile does not keep showing a ride.
	if a.presence != nil {
		close(a.presenceStop)
		a.presence.Close()
	}

	fmt.Println("Closing app: Disconnecting BLE...")

	// If a session is still recording, flush the latest metadata so the
	// workout can be offered for recovery on the next launch. Telemetry
	// samples are already on disk (appended as they were recorded).
	if a.isRecording {
		if err := a.recoveryService.UpdateMeta(a.buildRecoveryMeta()); err != nil {
			fmt.Println("Recovery flush error:", err)
		}
	}

	a.trainerService.Disconnect()
}

// buildRecoveryMeta captures the current session accumulators for the
// crash-recovery snapshot.
func (a *App) buildRecoveryMeta() recovery.Meta {
	return recovery.Meta{
		StartedAt:         a.sessionStart,
		RouteName:         a.currentRouteName,
		SessionActiveTime: a.sessionActiveTime,
		PeakHR:            a.peakHR,
		HRAt1Min:          a.hrAt1Min,
		HRAt2Min:          a.hrAt2Min,
		UpdatedAt:         time.Now(),
	}
}

// OpenFileFolder opens the system file explorer at the given file location.
func (a *App) OpenFileFolder(filename string) {
	absPath, err := filepath.Abs(filename)
	if err != nil {
		return
	}

	dir := filepath.Dir(absPath)

	var cmd *exec.Cmd

	// OS-specific file explorer handling
	switch stdruntime.GOOS {
	case "windows":
		cmd = exec.Command("explorer", "/select,", absPath)
	case "darwin":
		cmd = exec.Command("open", "-R", absPath)
	case "linux":
		cmd = exec.Command("xdg-open", dir)
	default:
		return
	}

	cmd.Start()
}

// SelectProfileImage opens a dialog to select an image and returns it as Base64.
func (a *App) SelectProfileImage() string {
	selection, err := runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "Select Profile Picture",
		Filters: []runtime.FileFilter{
			{DisplayName: "Images", Pattern: "*.png;*.jpg;*.jpeg"},
		},
	})

	if err != nil || selection == "" {
		return ""
	}

	// Read file
	bytes, err := os.ReadFile(selection)
	if err != nil {
		runtime.EventsEmit(a.ctx, "error", "Error reading image")
		return ""
	}

	// Convert to Base64 string to display easily in Frontend
	var base64Encoding string
	mimeType := "image/png" // Default detection could be better but this works for basic img tags
	if strings.HasSuffix(selection, ".jpg") || strings.HasSuffix(selection, ".jpeg") {
		mimeType = "image/jpeg"
	}

	base64Encoding = fmt.Sprintf("data:%s;base64,%s", mimeType, base64.StdEncoding.EncodeToString(bytes))
	return base64Encoding
}

// =====================
// LOCAL ACCOUNTS (HOME)
// =====================

// GetLocalAccounts fetches all registered profiles for the Home Screen.
func (a *App) GetLocalAccounts() []domain.ProfileSummary {
	return a.storageService.GetProfilesSummary()
}

// CreateLocalAccount generates a new isolated profile.
func (a *App) CreateLocalAccount(name string, avatar string, weight float64, ftp float64) (string, error) {
	id := fmt.Sprintf("%d", time.Now().UnixNano())

	acc := domain.LocalAccount{
		ID:        id,
		Name:      name,
		Avatar:    avatar,
		CreatedAt: time.Now(),
	}

	// Register in Master DB
	if err := a.storageService.CreateLocalAccount(acc); err != nil {
		return "", fmt.Errorf("Error in master db: %v", err)
	}

	// Initialize the isolated user DB
	if err := a.storageService.LoadUserDatabase(id); err != nil {
		return "", fmt.Errorf("Error loading user database: %v", err)
	}

	// Save settings into the new isolated DB
	defaultProfile := domain.UserProfile{
		Name:       name,
		Weight:     weight,
		BikeWeight: 9.0,
		FTP:        int(ftp),
		Units:      "metric",
		Photo:      avatar,
		Level:      1,
		CurrentXP:  0,
	}

	if err := a.storageService.UpdateProfile(defaultProfile); err != nil {
		return "", fmt.Errorf("Error when updating profile: %v", err)
	}

	return id, nil
}

// SelectLocalAccount is called when a user clicks their profile on the Home Screen.
func (a *App) SelectLocalAccount(id string) (string, error) {
	err := a.storageService.LoadUserDatabase(id)
	if err != nil {
		return "", err
	}

	profile, _ := a.storageService.GetProfile()
	if repairLevelProgress(&profile) {
		fmt.Printf("[XP] Repaired level progress: level %d, %d XP\n", profile.Level, profile.CurrentXP)
		if err := a.storageService.UpdateProfile(profile); err != nil {
			fmt.Println("[XP] Error saving repaired profile:", err)
		}
	}
	a.physicsEngine.UserWeight = profile.Weight
	a.physicsEngine.BikeWeight = profile.BikeWeight

	return "ok", nil
}

// EnsureEventModeProfile loads a shared profile used by the home event launcher.
// This keeps event sessions independent from manually created rider accounts.
func (a *App) EnsureEventModeProfile() (string, error) {
	const eventModeProfileID = "event-mode-shared"

	if err := a.storageService.LoadUserDatabase(eventModeProfileID); err != nil {
		return "", err
	}

	profile, _ := a.storageService.GetProfile()
	if profile.Name == "" || profile.Name == "New Rider" {
		profile.Name = "Event Mode"
	}
	if profile.Weight <= 0 {
		profile.Weight = 75
	}
	if profile.BikeWeight <= 0 {
		profile.BikeWeight = 9
	}
	if profile.FTP <= 0 {
		profile.FTP = 250
	}
	if profile.Units == "" {
		profile.Units = "metric"
	}
	if profile.Level <= 0 {
		profile.Level = 1
	}

	if err := a.storageService.UpdateProfile(profile); err != nil {
		return "", err
	}

	a.physicsEngine.UserWeight = profile.Weight
	a.physicsEngine.BikeWeight = profile.BikeWeight

	return "ok", nil
}

// GetDeviceConnectionState returns the current backend connection state for trainer and HR.
func (a *App) GetDeviceConnectionState() map[string]interface{} {
	trainerKind := "real"
	if a.isVirtualTrainer {
		trainerKind = "virtual"
	}

	return map[string]interface{}{
		"trainer_connected":    a.isTrainerConnected,
		"hr_connected":         a.isHRConnected,
		"trainer_kind":         trainerKind,
		"trainer_reconnecting": a.isTrainerConnected && a.trainerReconnecting.Load(),
		"hr_reconnecting":      a.isHRConnected && a.hrReconnecting.Load(),
	}
}

// DeleteLocalAccount removes a user profile and its associated data permanently.
func (a *App) DeleteLocalAccount(id string) error {
	return a.storageService.DeleteLocalAccount(id)
}

// ====================
// USER PROFILE & STATS
// ====================

// GetUserProfile returns the persisted user profile.
func (a *App) GetUserProfile() domain.UserProfile {
	u, _ := a.storageService.GetProfile()
	return u
}

// UpdateUserProfile updates the user profile and applies changes
// immediately to the physics engine.
//
// Level and XP are owned by the backend (ProcessGamification): the values sent
// by the frontend are ignored, so a stale or partial copy cannot overwrite them.
func (a *App) UpdateUserProfile(u domain.UserProfile) string {
	if stored, err := a.storageService.GetProfile(); err == nil {
		u.Level = stored.Level
		u.CurrentXP = stored.CurrentXP
	}
	if err := a.storageService.UpdateProfile(u); err != nil {
		return "Error updating profile"
	}

	// Apply changes in real time
	a.physicsEngine.UserWeight = u.Weight
	a.physicsEngine.BikeWeight = u.BikeWeight
	return "Profile Saved"
}

// GetActivities returns recent recorded activities.
func (a *App) GetActivities() []domain.Activity {
	activities, err := a.storageService.GetRecentActivities(-1)

	if err != nil {
		return []domain.Activity{}
	}
	return activities
}

// GetTotalStats returns aggregated statistics.
func (a *App) GetTotalStats() map[string]float64 {
	dist := a.storageService.GetTotalDistance()
	dur := a.storageService.GetTotalDuration()
	return map[string]float64{
		"total_km":   dist / 1000.0,
		"total_time": float64(dur),
	}
}

func (a *App) GetMonthlyActivities(year int, month int) []domain.Activity {
	monthStr := fmt.Sprintf("%04d-%02d", year, month)
	acts, _ := a.storageService.GetActivitiesByMonth(monthStr)
	return acts
}

func (a *App) GetPowerCurve() []domain.PowerRecord {
	return a.storageService.GetPowerCurve()
}

// ====================
// GPX & ROUTE HANDLING
// ====================

// SelectGPX opens a file dialog and loads the selected GPX route.
func (a *App) SelectGPX() string {
	selection, err := runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "Select the GPX Route", Filters: []runtime.FileFilter{{DisplayName: "GPX files", Pattern: "*.gpx"}},
	})
	if err != nil || selection == "" {
		return ""
	}

	points, err := a.gpxService.LoadAndProcess(selection)
	if err != nil {
		runtime.EventsEmit(a.ctx, "error", fmt.Sprintf("GPX error: %v", err))
		return ""
	}

	a.currentRouteName = filepath.Base(selection)

	totalDistKm := 0.0
	if len(points) > 0 {
		totalDistKm = points[len(points)-1].Distance / 1000.0
	}
	runtime.EventsEmit(a.ctx, "log", fmt.Sprintf("GPX Loaded: %d points | %.2f km", len(points), totalDistKm))

	return a.currentRouteName
}

// LoadPredefinedKOMSegment injects the built-in event climb into the active route state.
func (a *App) LoadPredefinedKOMSegment() (string, error) {
	points, err := a.gpxService.LoadAndProcessContent(gpx.GetBuiltInKOMSegmentGPX())
	if err != nil {
		return "", err
	}

	a.currentRouteName = "KOM Event Segment"

	totalDistKm := 0.0
	if len(points) > 0 {
		totalDistKm = points[len(points)-1].Distance / 1000.0
	}
	runtime.EventsEmit(a.ctx, "log", fmt.Sprintf("Built-in KOM loaded: %d points | %.2f km", len(points), totalDistKm))

	return a.currentRouteName, nil
}

// SetDirectGrade sets the trainer resistance to a direct grade percentage (hardcoded control).
func (a *App) SetDirectGrade(grade float64) error {
	a.currentDirectGrade = grade
	if a.trainerService != nil {
		a.trainerService.SetGrade(grade)
	}
	return nil
}

// SetKOMGradeSchedule creates a virtual KOM route with a custom grade schedule from frontend.
func (a *App) SetKOMGradeSchedule(grades string) (string, error) {
	gradeSchedule := []float64{0, 0, 1, 2, 3, 4, 5, 6, 6, 6, 6, 6}

	if grades != "" {
		var parsed []float64
		if err := json.Unmarshal([]byte(grades), &parsed); err == nil && len(parsed) > 0 {
			gradeSchedule = parsed
		}
	}

	numPoints := 30
	routeLen := 3000.0
	points := make([]domain.RoutePoint, numPoints)

	startLat := -23.560000
	startLon := -46.650000
	startEle := 760.0

	for i := 0; i < numPoints; i++ {
		pct := float64(i) / float64(numPoints-1)

		gradeIdx := pct * float64(len(gradeSchedule)-1)
		idx1 := int(gradeIdx)
		idx2 := idx1 + 1
		if idx2 >= len(gradeSchedule) {
			idx2 = len(gradeSchedule) - 1
		}
		t := gradeIdx - float64(idx1)
		grade := gradeSchedule[idx1] + t*(gradeSchedule[idx2]-gradeSchedule[idx1])

		lat := startLat - (float64(i) * 0.0012)
		lon := startLon - (float64(i) * 0.0012)
		dist := float64(i) * (routeLen / float64(numPoints))

		ele := startEle
		if i > 0 {
			segLen := routeLen / float64(numPoints)
			ele = points[i-1].Elevation + segLen*(grade/100)
		}

		points[i] = domain.RoutePoint{
			Latitude:  lat,
			Longitude: lon,
			Elevation: ele,
			Distance:  dist,
			Grade:     grade,
		}
	}

	a.gpxService.SetPoints(points)
	a.currentRouteName = "KOM Event Segment"
	runtime.EventsEmit(a.ctx, "log", fmt.Sprintf("KOM route set: %d points", len(points)))

	return a.currentRouteName, nil
}

// GetRoutePath returns all processed GPX points.
func (a *App) GetRoutePath() []domain.RoutePoint {
	return a.gpxService.GetAllPoints()
}

// GetElevationProfile returns only elevation values for charting.
func (a *App) GetElevationProfile() []float64 {
	points := a.gpxService.GetAllPoints()
	elevations := make([]float64, len(points))
	for i, p := range points {
		elevations[i] = p.Elevation
	}
	return elevations
}

// SaveGeneratedGPX receives points from the frontend and creates a GPX file.
func (a *App) SaveGeneratedGPX(name string, points []ExportPoint) string {
	if name == "" {
		name = fmt.Sprintf("route_%s", time.Now().Format("20060102_1504"))
	}

	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<gpx version="1.1" creator="Argus Cyclist">
  <trk>
    <name>`)
	sb.WriteString(name)
	sb.WriteString(`</name>
    <trkseg>
`)

	for _, p := range points {
		sb.WriteString(fmt.Sprintf(`      <trkpt lat="%.6f" lon="%.6f"><ele>%.2f</ele></trkpt>
`, p.Lat, p.Lon, p.Ele))
	}

	sb.WriteString(`    </trkseg>
  </trk>
</gpx>`)

	// 2. Ensures that the routes folder exists.
	routesDir := "routes"
	if _, err := os.Stat(routesDir); os.IsNotExist(err) {
		os.Mkdir(routesDir, 0755)
	}

	// 3. Save the file.
	filename := fmt.Sprintf("%s.gpx", name)
	fullPath := filepath.Join(routesDir, filename)

	err := os.WriteFile(fullPath, []byte(sb.String()), 0644)
	if err != nil {
		return "Error saving file: " + err.Error()
	}

	return "Saved: " + fullPath
}

// =======================
// WINDOW & DEVICE CONTROL
// =======================

// ToggleAlwaysOnTop toggles the window always-on-top state.
func (a *App) ToggleAlwaysOnTop(on bool) {
	runtime.WindowSetAlwaysOnTop(a.ctx, on)
}

// ConnectTrainer connects to the training roller using the MAC address selected by the user.
func (a *App) ConnectTrainer(macAddress string) (string, error) {
	if a.isTrainerConnected && a.trainerService != nil {
		a.trainerService.Disconnect()
	}

	if _, isReal := a.trainerService.(*ble.RealService); !isReal {
		a.trainerService = ble.NewRealService()
	}
	a.trainerReconnecting.Store(false)
	a.clearTrainerGear()
	a.attachLinkHandler()

	statusCallback := func(stage string, data string) {
		runtime.EventsEmit(a.ctx, "ble_connection_status", map[string]string{"stage": stage, "msg": data})
	}

	if err := a.trainerService.ConnectTrainer(macAddress, statusCallback); err != nil {
		return "Trainer Error", err
	}

	a.isTrainerConnected = true
	a.isVirtualTrainer = false
	a.simPower = 0
	return "Trainer Connected", nil
}

// ConnectVirtualTrainer overrides the real BLE service with a mock generator
// to allow software testing and presentation without physical hardware.
func (a *App) ConnectVirtualTrainer() (string, error) {
	if a.fairMode {
		return "Simulator disabled", fmt.Errorf("Fair Mode is on: the simulator is disabled")
	}
	if a.isTrainerConnected {
		// If something is already connected (real or another mock), disconnect it first.
		a.trainerService.Disconnect()
	}

	// Injects the Mock (Virtual Trainer) dependency.
	a.trainerService = ble.NewMockService()
	a.clearTrainerGear()

	statusCallback := func(stage string, data string) {
		runtime.EventsEmit(a.ctx, "ble_connection_status", map[string]string{"stage": stage, "msg": data})
	}

	if err := a.trainerService.ConnectTrainer("", statusCallback); err != nil {
		return "Simulator Error", err
	}

	a.isTrainerConnected = true
	a.isVirtualTrainer = true
	a.simPower = 0
	return "Simulator Active", nil
}

// DisconnectTrainer explicitly disconnects the active trainer (real or virtual)
// allowing the user to switch between simulation and real hardware.
func (a *App) DisconnectTrainer() string {
	if a.isTrainerConnected && a.trainerService != nil {
		a.trainerService.Disconnect()
		a.isTrainerConnected = false
	}
	a.trainerReconnecting.Store(false)
	a.isVirtualTrainer = false
	a.simPower = 0
	a.clearTrainerGear()
	return "Disconnected"
}

// ConnectHeartRate connects to a heart rate monitor using the MAC address.
func (a *App) ConnectHeartRate(macAddress string) (string, error) {
	if a.isHRConnected {
		return "HR Already Connected", nil
	}

	a.hrReconnecting.Store(false)
	a.attachLinkHandler()

	statusCallback := func(stage string, data string) {
		runtime.EventsEmit(a.ctx, "ble_connection_status", map[string]string{"stage": stage, "msg": data})
	}

	if err := a.trainerService.ConnectHR(macAddress, statusCallback); err != nil {
		return "HR Error", err
	}

	a.isHRConnected = true

	if a.isRecording {
		a.trainerService.SubscribeStats(a.telemetryChan)
	}

	return "HR Monitor Connected", nil
}

// DisconnectHeartRate explicitly disconnects the HR monitor at the hardware level.
func (a *App) DisconnectHeartRate() string {
	if a.isHRConnected && a.trainerService != nil {
		a.trainerService.DisconnectHR()
		a.isHRConnected = false
	}
	a.hrReconnecting.Store(false)
	return "Disconnected"
}

// attachLinkHandler subscribes to dropped/restored links of the active BLE
// service. Services without automatic reconnection (the simulator) are skipped.
func (a *App) attachLinkHandler() {
	if monitor, ok := a.trainerService.(domain.LinkMonitor); ok {
		monitor.SetLinkHandler(a.onLinkEvent)
	}
	if reporter, ok := a.trainerService.(domain.GearReporter); ok {
		reporter.SetGearHandler(a.onGearEvent)
	}
}

// onGearEvent is called by the BLE service when a trainer with its own shifter
// reports its gear (on connect and on every shift).
func (a *App) onGearEvent(gear domain.TrainerGear) {
	a.emitEvent("trainer_gear", gear)
}

// clearTrainerGear hides the gear readout when the trainer goes away.
func (a *App) clearTrainerGear() {
	a.emitEvent("trainer_gear", nil)
}

// onLinkEvent is called by the BLE service from its own goroutine when a device
// drops or comes back. The session keeps running: the game loop coasts on zero
// power while the link is down, and telemetry resumes once it is restored.
func (a *App) onLinkEvent(device domain.LinkDevice, state domain.LinkState) {
	lost := state == domain.LinkLost
	if device == domain.LinkDeviceTrainer {
		a.trainerReconnecting.Store(lost)
	} else {
		a.hrReconnecting.Store(lost)
	}
	if a.ctx == nil {
		return
	}
	runtime.EventsEmit(a.ctx, "ble_link", map[string]string{
		"device": string(device),
		"state":  string(state),
	})
}

// =================
// SESSION LIFECYCLE
// =================

// ToggleSession starts, pauses, or resumes a training session.
func (a *App) ToggleSession() string {
	if a.isRecording {
		if a.isPaused {
			return a.resumeSession()
		}
		return a.pauseSession()
	}
	return a.startSession()
}

// startSession initializes a new training session.
func (a *App) startSession() string {
	// Requires that at least the Trainer is connected
	if !a.isTrainerConnected {
		runtime.EventsEmit(a.ctx, "error", "Trainer not connected! Go to Settings.")
		return "Error: Trainer Disconnected"
	}

	if a.activeWorkout != nil {
		a.isInWorkout = true
		runtime.EventsEmit(a.ctx, "log", "Workout Mode: ACTIVATED")
	} else {
		a.isInWorkout = false
	}

	a.applyEventRiderWeight()
	a.sessionPowerData = []int{}
	a.sessionHRData = []int{}
	a.sessionSampler = fit.SecondResampler{}
	a.currentDist = 0
	a.currentSpeed = 0
	a.sessionStart = time.Now()
	a.sessionActiveTime = 0
	a.workoutStartTimeOffset = 0
	a.sessionPowerSum = 0
	a.sessionTicks = 0
	a.workoutIntensity = 1.0
	a.sessionElevationGain = 0.0
	a.lastAltitude = -9999.0

	// Clear the .FIT file array from memory to avoid altering routes.
	if a.fitService != nil {
		a.fitService.StartSession(a.sessionStart)
	}

	// Start crash-recovery autosave for this session.
	if err := a.recoveryService.Begin(a.buildRecoveryMeta()); err != nil {
		fmt.Println("Recovery snapshot error:", err)
	}

	a.isRecording = true
	a.isPaused = false
	a.presenceTelemetry.Store(nil)

	ctx, cancel := context.WithCancel(context.Background())
	a.cancelSim = cancel

	if err := a.trainerService.SubscribeStats(a.telemetryChan); err != nil {
		cancel()
		return fmt.Sprintf("Erro Subscribe: %v", err)
	}

	go a.gameLoop(ctx, a.telemetryChan)

	runtime.EventsEmit(a.ctx, "status_change", "RECORDING")
	return "Started"
}

// pauseSession pauses the current session.
func (a *App) pauseSession() string {
	a.isPaused = true
	runtime.EventsEmit(a.ctx, "status_change", "PAUSED")
	return "Paused"
}

// resumeSession resumes a paused session.
func (a *App) resumeSession() string {
	a.isPaused = false
	runtime.EventsEmit(a.ctx, "status_change", "RECORDING")
	return "Recording"
}

// InitiateCooldown begins the 2-minute Heart Rate Recovery tracking phase.
func (a *App) InitiateCooldown() (string, error) {
	a.isCooldown = true
	a.isPaused = false
	a.cooldownStart = time.Now()

	a.peakHR = 0
	if len(a.sessionHRData) > 0 {
		a.peakHR = a.sessionHRData[len(a.sessionHRData)-1]
	}

	a.hrAt1Min = 0
	a.hrAt2Min = 0

	runtime.EventsEmit(a.ctx, "status_change", "COOLDOWN")
	return "COOLDOWN", nil
}

// FinishSession finalizes the current training session.
// It calculates statistics, saves the activity to the database,
// exports the FIT file, and resets the application state.
func (a *App) FinishSession() (SessionSummary, error) {
	newFTP := 0
	if a.activeWorkout != nil && a.activeWorkout.IsTest {
		switch a.activeWorkout.TestType {
		case "ramp":
			best1 := a.calculateMMP(a.sessionPowerData, 60)
			newFTP = int(float64(best1) * 0.75)
		case "ftp20":
			best20 := a.calculateMMP(a.sessionPowerData, 1200)
			newFTP = int(float64(best20) * 0.95)
		case "vo2max5":
			best5 := a.calculateMMP(a.sessionPowerData, 300)
			newFTP = int(float64(best5) * 0.80)
		}
	}

	if !a.isRecording {
		return SessionSummary{}, fmt.Errorf("not recording")
	}

	if a.cancelSim != nil {
		a.cancelSim()
	}

	workoutsDir := "workouts"
	if err := os.MkdirAll(workoutsDir, 0755); err != nil {
		runtime.EventsEmit(a.ctx, "error", "Error creating workouts directory")
		workoutsDir = "."
	}

	durationSec := a.sessionActiveTime
	avgPower := 0
	if a.sessionTicks > 0 {
		avgPower = int(a.sessionPowerSum) / a.sessionTicks
	}

	var avgSpeed float64 = 0.0
	if durationSec > 0 {
		avgSpeed = (a.currentDist / durationSec) * 3.6
	}

	routeName := a.currentRouteName
	if routeName == "" {
		routeName = "Free Training"
	}

	userProfile := a.GetUserProfile()
	userWeight := userProfile.Weight
	if userWeight == 0 {
		userWeight = 75
	}
	userFTP := userProfile.FTP
	if userFTP == 0 {
		userFTP = 200
	}

	userMaxHR := userProfile.MaxHR
	userRestingHR := userProfile.RestingHR
	if userRestingHR <= 0 {
		userRestingHR = 60 // Safety fallback
	}

	// Calculate Average and Max HR for the session
	var hrSum int
	var hrTicks int
	var sessionMaxHR int
	for _, hr := range a.sessionHRData {
		if hr > 0 {
			hrSum += hr
			hrTicks++
			if hr > sessionMaxHR {
				sessionMaxHR = hr
			}
		}
	}
	avgHR := 0
	if hrTicks > 0 {
		avgHR = hrSum / hrTicks
	}

	np := fit.CalculateNormalizedPower(a.sessionPowerData)
	intensityFactor := fit.CalculateIntensityFactor(np, userFTP)
	tss := fit.CalculateTSS(int(durationSec), np, intensityFactor, userFTP)
	calories := fit.CalculateCalories(avgPower, int(durationSec))
	zones := fit.CalculatePowerZones(a.sessionPowerData, userFTP)
	hrZones := fit.CalculateHRZones(a.sessionHRData, userMaxHR)
	trimpScore := fit.CalculateTRIMP(int(durationSec), avgHR, userMaxHR, userRestingHR)
	decoupling := fit.CalculateAerobicDecoupling(a.sessionPowerData, a.sessionHRData)

	intervals := []int{1, 5, 15, 30, 60, 300, 600, 1200}
	for _, duration := range intervals {
		bestWatts := a.calculateMMP(a.sessionPowerData, duration)
		if bestWatts > 0 {
			wkg := float64(bestWatts) / userWeight
			record := domain.PowerRecord{
				Duration: duration,
				Watts:    bestWatts,
				Wkg:      wkg,
				Date:     time.Now(),
			}
			a.storageService.CheckAndUpdateRecord(record)
		}
	}

	fileName := fmt.Sprintf("workout_%s.fit", time.Now().Format("2006-01-02_15-04-05"))
	fullPath := filepath.Join(workoutsDir, fileName)

	hrr1 := 0
	if a.hrAt1Min > 0 && a.peakHR > 0 {
		hrr1 = a.peakHR - a.hrAt1Min
	}
	hrr2 := 0
	if a.hrAt2Min > 0 && a.peakHR > 0 {
		hrr2 = a.peakHR - a.hrAt2Min
	}

	activity := domain.Activity{
		RouteName:         routeName,
		Filename:          fullPath,
		TotalDistance:     a.currentDist,
		Duration:          int64(durationSec),
		AvgPower:          avgPower,
		AvgSpeed:          avgSpeed,
		ElevationGain:     a.sessionElevationGain,
		NormalizedPower:   np,
		IntensityFactor:   intensityFactor,
		TSS:               tss,
		TRIMP:             trimpScore,
		AerobicDecoupling: decoupling,
		AvgHR:             avgHR,
		MaxHR:             sessionMaxHR,
		Calories:          calories,
		CreatedAt:         time.Now(),
		TimeInHRZones:     hrZones,
		PeakHR:            a.peakHR,
		HRR1:              hrr1,
		HRR2:              hrr2,
		UploadedToStrava:  false,
	}

	gamificationResult := a.ProcessGamification(activity)

	if err := a.storageService.SaveActivity(activity); err != nil {
		fmt.Println("Database save error:", err)
	}

	// Auto-update component wear based on activity distance
	distKm := a.currentDist / 1000.0
	if distKm > 0 {
		a.updateComponentUsage(distKm)
	}

	if err := a.fitService.Save(fullPath); err != nil {
		a.emitEvent("error", "Error saving FIT file")
	} else {
		absPath, _ := filepath.Abs(fullPath)
		a.emitEvent("log", fmt.Sprintf("Workout saved: %s", absPath))

		// The workout is safely persisted: drop the recovery snapshot. Keep
		// it around if the FIT file could not be written so the session can
		// still be rescued on the next launch.
		if err := a.recoveryService.Clear(); err != nil {
			fmt.Println("Recovery cleanup error:", err)
		}
	}

	a.isRecording = false
	a.isPaused = false
	a.currentDist = 0
	a.currentSpeed = 0
	a.sessionPowerData = []int{}
	a.sessionHRData = []int{}
	a.sessionSampler = fit.SecondResampler{}
	a.isCooldown = false
	a.peakHR = 0
	a.hrAt1Min = 0
	a.hrAt2Min = 0

	a.emitEvent("status_change", "IDLE")

	return SessionSummary{
		Activity:     activity,
		Zones:        zones,
		NewFTP:       newFTP,
		NewMaxHR:     sessionMaxHR,
		Gamification: gamificationResult,
	}, nil
}

// DiscardSession cancels the current session without saving any data.
// Connected devices remain active. All session accumulators are reset
// so that a new session starts from a clean state.
func (a *App) DiscardSession() string {
	if a.isRecording {
		if a.cancelSim != nil {
			a.cancelSim()
		}
		a.isRecording = false
		a.isPaused = false
	}
	a.cancelSim = nil

	a.clearEventRiderWeight()

	// Para o fluxo de telemetria (BLE mock) sem desconectar hardware
	if a.trainerService != nil {
		a.trainerService.UnsubscribeStats()
	}

	a.currentDist = 0
	a.currentSpeed = 0
	a.sessionPowerData = nil
	a.sessionHRData = nil
	a.sessionSampler = fit.SecondResampler{}
	a.sessionPowerSum = 0
	a.sessionTicks = 0
	a.sessionActiveTime = 0
	a.sessionElevationGain = 0.0
	a.lastAltitude = -9999.0
	a.sessionStart = time.Time{}
	a.workoutStartTimeOffset = 0
	a.isCooldown = false
	a.peakHR = 0
	a.hrAt1Min = 0
	a.hrAt2Min = 0

	a.UnloadWorkout()

	// The user explicitly discarded the session: drop the recovery snapshot.
	if err := a.recoveryService.Clear(); err != nil {
		fmt.Println("Recovery cleanup error:", err)
	}

	runtime.EventsEmit(a.ctx, "status_change", "IDLE")
	runtime.EventsEmit(a.ctx, "workout_finished", "canceled")

	return "Discarded"
}

// PendingRecovery summarizes an unfinished session found on disk.
type PendingRecovery struct {
	StartedAt   time.Time `json:"started_at"`
	ActiveTime  int       `json:"active_time"` // Seconds of active riding
	DistanceKm  float64   `json:"distance_km"`
	RouteName   string    `json:"route_name"`
	SampleCount int       `json:"sample_count"`
}

// CheckPendingRecovery returns the snapshot of an unfinished session left
// behind by a crash or an unexpected shutdown, or nil when there is none.
// Snapshots too short to be worth recovering are discarded silently.
func (a *App) CheckPendingRecovery() *PendingRecovery {
	if a.isRecording {
		return nil
	}

	meta, samples, err := a.recoveryService.Load()
	if err != nil {
		if !errors.Is(err, recovery.ErrNoPending) {
			fmt.Println("Recovery check error:", err)
		}
		return nil
	}

	if !meta.Meaningful(len(samples)) {
		if err := a.recoveryService.Clear(); err != nil {
			fmt.Println("Recovery cleanup error:", err)
		}
		return nil
	}

	pending := &PendingRecovery{
		StartedAt:   meta.StartedAt,
		ActiveTime:  int(meta.SessionActiveTime),
		RouteName:   meta.RouteName,
		SampleCount: len(samples),
	}
	if len(samples) > 0 {
		pending.DistanceKm = samples[len(samples)-1].TotalDistance / 1000.0
	}
	return pending
}

// RecoverPendingSession finalizes an unfinished session found on disk.
// It rebuilds the in-memory session state from the recovery snapshot and
// reuses FinishSession, so the recovered workout produces the usual FIT
// file, database activity and summary.
func (a *App) RecoverPendingSession() (SessionSummary, error) {
	if a.isRecording {
		return SessionSummary{}, fmt.Errorf("cannot recover: a session is already recording")
	}

	meta, samples, err := a.recoveryService.Load()
	if err != nil {
		return SessionSummary{}, err
	}
	if !meta.Meaningful(len(samples)) {
		a.recoveryService.Clear()
		return SessionSummary{}, fmt.Errorf("pending session is too short to recover")
	}

	// Rebuild the session accumulators from the recorded samples.
	a.sessionStart = meta.StartedAt
	a.sessionActiveTime = meta.SessionActiveTime
	a.currentRouteName = meta.RouteName
	a.peakHR = meta.PeakHR
	a.hrAt1Min = meta.HRAt1Min
	a.hrAt2Min = meta.HRAt2Min
	a.isPaused = false
	a.isCooldown = false
	a.isInWorkout = false
	a.workoutStartTimeOffset = 0

	a.sessionPowerData = make([]int, 0, int(meta.SessionActiveTime)+1)
	a.sessionHRData = make([]int, 0, int(meta.SessionActiveTime)+1)
	a.sessionSampler = fit.SecondResampler{}
	a.sessionPowerSum = 0
	a.sessionTicks = 0
	a.currentDist = 0
	a.currentSpeed = 0
	a.sessionElevationGain = 0.0
	a.lastAltitude = -9999.0

	a.fitService.StartSession(meta.StartedAt)
	var prevTimestamp time.Time
	for i, sample := range samples {
		a.fitService.AddRecord(sample)

		power := int(sample.Power)
		if power < 0 {
			power = 0
		}
		// Rebuild the 1 Hz series from the sample timestamps. Paused time is
		// not recorded, so a gap longer than the sensor timeout is treated as
		// a pause rather than as active seconds.
		dt := 0.0
		if i > 0 {
			dt = sample.Timestamp.Sub(prevTimestamp).Seconds()
			if dt > 5 {
				dt = 0
			}
		}
		prevTimestamp = sample.Timestamp
		powers, hrs := a.sessionSampler.Add(dt, power, int(sample.HeartRate))
		a.sessionPowerData = append(a.sessionPowerData, powers...)
		a.sessionHRData = append(a.sessionHRData, hrs...)
		a.sessionPowerSum += uint64(power)
		a.sessionTicks++
		a.currentDist = sample.TotalDistance
		a.sessionElevationGain = sample.ElevationGain
		a.lastAltitude = sample.Altitude
	}

	// FinishSession requires an active recording flag.
	a.isRecording = true
	return a.FinishSession()
}

// DiscardPendingRecovery deletes a pending recovery snapshot without
// restoring it.
func (a *App) DiscardPendingRecovery() string {
	if err := a.recoveryService.Clear(); err != nil {
		return fmt.Sprintf("Error: %v", err)
	}
	return "Discarded"
}

// DisconnectDevice disconnects all BLE devices.
// If a session is active, it is immediately stopped and discarded.
func (a *App) DisconnectDevice() string {
	if a.isRecording {
		if a.cancelSim != nil {
			a.cancelSim()
		}
		a.isRecording = false
		a.isPaused = false
	}

	a.trainerService.Disconnect()
	a.isTrainerConnected = false
	a.isHRConnected = false
	a.isVirtualTrainer = false
	a.trainerReconnecting.Store(false)
	a.hrReconnecting.Store(false)
	a.simPower = 0

	runtime.EventsEmit(a.ctx, "status_change", "IDLE")
	return "Disconnected"
}

// gameLoop is the core simulation loop.
// It processes telemetry input, applies physics,
// updates distance, controls trainer resistance,
// records FIT data, and emits frontend events.
func (a *App) gameLoop(ctx context.Context, input <-chan domain.Telemetry) {
	lastUpdate := time.Now()
	var currentPower int16 = 0
	var currentHR uint8 = 0
	var currentCadence uint8 = 0

	lastPowerTime := time.Now()
	lastHRTime := time.Now()
	sensorTimeout := 5 * time.Second
	totalRouteDistance := a.gpxService.GetTotalDistance()

	lastSentPower := -1
	lastSentGrade := -999.0
	currentMode := ""
	lastRoutePos := -1.0

	// Crash-recovery autosave bookkeeping.
	lastRecoverySync := time.Now()
	recoveryAutosaveWarned := false

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	lastInput := time.Now()

	for {
		var rawData domain.Telemetry
		select {
		case <-ctx.Done():
			return
		case rawData = <-input:
			lastInput = time.Now()
		case <-ticker.C:
			// No notification for a whole tick: the trainer stopped streaming
			// (dropped link, reconnect in progress). Run the loop with an empty
			// sample so the sensor timeout zeroes power and the rider coasts to a
			// stop instead of the session freezing on the last values.
			if time.Since(lastInput) < time.Second {
				continue
			}
			rawData = domain.Telemetry{Power: -1}
		}

		if rawData.Power != -1 {
			currentPower = rawData.Power

			// FILTER: Ignores Cadence = 0 if it's just an empty BLE data page.
			// It only drops to 0 if the cyclist actually stops pedaling (Power == 0).
			if rawData.Cadence > 0 {
				currentCadence = rawData.Cadence
			} else if currentPower == 0 {
				currentCadence = 0
			}

			lastPowerTime = time.Now()
		}
		if rawData.HeartRate > 0 {
			currentHR = rawData.HeartRate
			lastHRTime = time.Now()
		}

		// Only on real power samples: HR-only and synthetic samples keep
		// currentPower, so adding the override there would accumulate it.
		if a.isVirtualTrainer && rawData.Power != -1 {
			currentPower += a.simPower
		}

		now := time.Now()

		if a.isCooldown {
			lastUpdate = now
			elapsed := now.Sub(a.cooldownStart).Seconds()
			timeLeft := int(120.0 - elapsed)

			if elapsed >= 60.0 && a.hrAt1Min == 0 {
				a.hrAt1Min = int(currentHR)
			}

			if elapsed >= 120.0 && a.hrAt2Min == 0 {
				a.hrAt2Min = int(currentHR)
				a.isCooldown = false

				summary, _ := a.FinishSession()
				runtime.EventsEmit(a.ctx, "cooldown_complete", summary)
			} else {
				runtime.EventsEmit(a.ctx, "cooldown_update", map[string]interface{}{
					"time_left":  timeLeft,
					"current_hr": int(currentHR),
				})
			}
			continue
		}

		if a.isPaused {
			lastUpdate = now
			a.currentSpeed = 0
			runtime.EventsEmit(a.ctx, "telemetry_update", domain.Telemetry{
				Power: currentPower, Cadence: currentCadence, HeartRate: currentHR,
				Speed: 0, TotalDistance: a.currentDist, CurrentGrade: 0,
				RiderWeight: a.physicsEngine.UserWeight,
			})
			continue
		}

		dt := now.Sub(lastUpdate).Seconds()
		lastUpdate = now

		a.sessionActiveTime += dt

		if a.isRecording {
			a.sessionPowerSum += uint64(currentPower)
			a.sessionTicks++
			// One entry per second of active time, not per notification.
			powers, hrs := a.sessionSampler.Add(dt, int(currentPower), int(currentHR))
			a.sessionPowerData = append(a.sessionPowerData, powers...)
			a.sessionHRData = append(a.sessionHRData, hrs...)
		}

		// Periodically refresh the recovery metadata. Telemetry samples
		// are appended to disk in lockstep with the FIT records below.
		if a.isRecording && now.Sub(lastRecoverySync) >= 5*time.Second {
			lastRecoverySync = now
			if err := a.recoveryService.UpdateMeta(a.buildRecoveryMeta()); err != nil && !recoveryAutosaveWarned {
				recoveryAutosaveWarned = true
				fmt.Println("Recovery autosave error:", err)
			}
		}

		if now.Sub(lastPowerTime) > sensorTimeout {
			currentPower = 0
			currentCadence = 0
		}
		if now.Sub(lastHRTime) > sensorTimeout {
			currentHR = 0
		}

		// ===================================
		// Training Control Logic (ERG vs SIM)
		// ===================================

		// We obtain the current point of the route to determine the slope and coordinates.
		routePos := a.currentDist
		if totalRouteDistance > 0 {
			routePos = math.Mod(a.currentDist, totalRouteDistance)
		}
		routePoint := a.gpxService.GetPointAtDistance(routePos)

		// Variables for the workout state
		targetWatts := 0
		remainingSegmentTime := 0
		currentSegmentIdx := -1
		nextTarget := 0
		workoutName := ""
		completionPct := 0.0

		if a.isInWorkout && a.activeWorkout != nil {
			// --- ERG MODE (WORKOUT ACTIVE) ---

			// Ensure the trainer is in ERG mode.
			if currentMode != "ERG" {
				a.trainerService.SetTrainerMode("ERG")
				currentMode = "ERG"
			}

			elapsed := a.sessionActiveTime - a.workoutStartTimeOffset
			timeAccumulator := 0.0

			foundSegment := false
			for i, seg := range a.activeWorkout.Segments {
				segDur := float64(seg.DurationSeconds)

				if elapsed >= timeAccumulator && elapsed < (timeAccumulator+segDur) {
					foundSegment = true
					currentSegmentIdx = seg.Index
					workoutName = a.activeWorkout.Metadata.Name
					segmentElapsed := elapsed - timeAccumulator
					remainingSegmentTime = int(segDur - segmentElapsed)

					progress := segmentElapsed / segDur
					targetFactor := seg.StartFactor + (seg.EndFactor-seg.StartFactor)*progress

					userFTP := float64(a.GetUserProfile().FTP)
					if userFTP == 0 {
						userFTP = 200
					}
					targetWatts = int(targetFactor * userFTP * a.workoutIntensity)

					if seg.FreeRide {
						if currentMode != "SIM" {
							a.trainerService.SetTrainerMode("SIM")
							currentMode = "SIM"
						}
						if math.Abs(1.0-lastSentGrade) > 0.1 {
							a.trainerService.SetGrade(1.0)
							lastSentGrade = 1.0
						}
					} else {
						if currentMode != "ERG" {
							a.trainerService.SetTrainerMode("ERG")
							currentMode = "ERG"
						}
						if targetWatts != lastSentPower {
							a.trainerService.SetPower(float64(targetWatts))
							lastSentPower = targetWatts
						}
					}

					if i+1 < len(a.activeWorkout.Segments) {
						nextTarget = int(a.activeWorkout.Segments[i+1].StartFactor * userFTP)
					}
					break
				}
				timeAccumulator += segDur
			}

			// Global progress calculation
			if a.activeWorkout.TotalDuration > 0 {
				completionPct = (elapsed / float64(a.activeWorkout.TotalDuration)) * 100
			}

			// If the time exceeds the total, exit workout mode but CONTINUE the session in SIM mode.
			if !foundSegment && elapsed > float64(a.activeWorkout.TotalDuration) {
				a.isInWorkout = false

				runtime.EventsEmit(a.ctx, "workout_finished", "completed")

				continue
			}

		} else {
			// --- SIM MODE (FREE ROUTES/GPX) ---

			//Ensure the trainer is in SIM mode.
			if currentMode != "SIM" {
				a.trainerService.SetTrainerMode("SIM")
				currentMode = "SIM"
			}

			// Use direct grade if set (KOM mode), otherwise use GPX route grade
			activeGrade := routePoint.Grade
			if a.currentDirectGrade != 0 {
				activeGrade = a.currentDirectGrade
			}

			// Applies the route slope (grid) to the roller
			// Optimization: Only sends if changes exceed 0.1%
			if math.Abs(activeGrade-lastSentGrade) > 0.1 {
				a.trainerService.SetGrade(activeGrade)
				lastSentGrade = activeGrade
			}
		}

		// ========================
		// PHYSICS and STATE UPDATE
		// ========================

		activeGrade := routePoint.Grade
		if a.currentDirectGrade != 0 {
			activeGrade = a.currentDirectGrade
		}

		// Inertia: speed evolves from the previous value instead of jumping to the
		// steady state, so standing starts, coasting and grade changes feel real.
		prevSpeed := a.currentSpeed
		a.currentSpeed = a.physicsEngine.Step(prevSpeed, float64(currentPower), activeGrade, dt)
		speedMs := a.currentSpeed
		a.currentDist += (prevSpeed + speedMs) / 2 * dt

		if a.lastAltitude != -9999.0 {
			if lastRoutePos == -1.0 || routePos >= lastRoutePos {
				if routePoint.Elevation > a.lastAltitude {
					a.sessionElevationGain += (routePoint.Elevation - a.lastAltitude)
				}
			}
		}
		a.lastAltitude = routePoint.Elevation
		lastRoutePos = routePos

		// ==============================
		// NOTIFICATIONS FOR THE FRONTEND
		// ==============================

		// 1. Telemetry Package (Speedometer, Map, Graph)
		fullTelemetry := domain.Telemetry{
			Timestamp: now, Power: currentPower, Cadence: currentCadence, HeartRate: currentHR,
			Speed: speedMs * 3.6, TotalDistance: a.currentDist, CurrentGrade: routePoint.Grade,
			Latitude: routePoint.Latitude, Longitude: routePoint.Longitude, Altitude: routePoint.Elevation,
			ElevationGain: a.sessionElevationGain,
			RiderWeight:   a.physicsEngine.UserWeight,
			Elapsed:       a.sessionActiveTime,
		}
		a.fitService.AddRecord(fullTelemetry)
		a.presenceTelemetry.Store(&fullTelemetry)
		if a.isRecording {
			if err := a.recoveryService.AppendSample(fullTelemetry); err != nil && !recoveryAutosaveWarned {
				recoveryAutosaveWarned = true
				fmt.Println("Recovery autosave error:", err)
			}
		}
		runtime.EventsEmit(a.ctx, "telemetry_update", fullTelemetry)

		// 2. Training State Package (Only if you are training)
		if a.isInWorkout {
			isFreeRide := false
			segDuration := 0
			if currentSegmentIdx >= 0 && currentSegmentIdx < len(a.activeWorkout.Segments) {
				isFreeRide = a.activeWorkout.Segments[currentSegmentIdx].FreeRide
				segDuration = a.activeWorkout.Segments[currentSegmentIdx].DurationSeconds
			}

			workoutState := domain.WorkoutState{
				IsActive:          true,
				WorkoutName:       workoutName,
				CurrentSegmentIdx: currentSegmentIdx,
				SegmentTimeRemain: remainingSegmentTime,
				SegmentDuration:   segDuration,
				TargetPower:       targetWatts,
				NextTargetPower:   nextTarget,
				CompletionPercent: completionPct,
				IntensityPct:      int(a.workoutIntensity * 100),
				IsFreeRide:        isFreeRide,
			}
			runtime.EventsEmit(a.ctx, "workout_status", workoutState)
		}
	}
}

// SetPowerTarget sets the target power for ERG mode.
func (a *App) SetPowerTarget(watts float64) {
	if a.trainerService != nil {
		a.trainerService.SetPower(watts)
	}
}

// SetTrainerMode switches between SIM and ERG
func (a *App) SetTrainerMode(mode string) {
	if a.trainerService != nil {
		a.trainerService.SetTrainerMode(mode)
	}
}

// ChangePowerSimulation is a placeholder for manual power simulation.
func (a *App) ChangePowerSimulation(delta int) int {
	if a.fairMode {
		a.simPower = 0
		a.emitFairModeRefusal()
		return 0
	}
	if !a.isVirtualTrainer {
		a.simPower = 0
		return 0
	}
	a.simPower += int16(delta)

	if a.simPower < -500 {
		a.simPower = -500
	}

	return int(a.simPower)
}

func (a *App) calculateMMP(data []int, window int) int {
	if len(data) < window {
		return 0
	}

	maxSum := 0
	currentSum := 0

	for i := 0; i < window; i++ {
		currentSum += data[i]
	}
	maxSum = currentSum

	for i := window; i < len(data); i++ {
		currentSum += data[i] - data[i-window]
		if currentSum > maxSum {
			maxSum = currentSum
		}
	}

	return maxSum / window
}

// LoadWorkout loads a ZWO and prepares the system.
func (a *App) LoadWorkout() string {
	selection, err := runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "Select Workout", Filters: []runtime.FileFilter{{DisplayName: "ZWO Files", Pattern: "*.zwo"}},
	})
	if err != nil || selection == "" {
		return ""
	}

	wo, err := a.workoutService.LoadZWO(selection)
	if err != nil {
		runtime.EventsEmit(a.ctx, "error", err.Error())
		return ""
	}

	a.activeWorkout = wo

	if a.isRecording {
		a.workoutStartTimeOffset = a.sessionActiveTime
		a.isInWorkout = true
	} else {
		a.workoutStartTimeOffset = 0
	}

	// Sends the complete structure to the frontend to draw the graph.
	runtime.EventsEmit(a.ctx, "workout_loaded", wo)
	return "Workout Loaded"
}

// RepeatWorkout allows restarting the currently loaded workout without stopping the session
func (a *App) RepeatWorkout() string {
	if a.activeWorkout == nil {
		return "No workout loaded"
	}

	if a.isRecording {
		a.workoutStartTimeOffset = a.sessionActiveTime
	} else {
		a.workoutStartTimeOffset = 0
	}

	a.isInWorkout = true
	runtime.EventsEmit(a.ctx, "workout_loaded", a.activeWorkout)
	return "Workout Repeated"
}

// StartWorkout specifically initiates workout mode.
func (a *App) StartWorkout() {
	if a.activeWorkout == nil {
		return
	}
	a.isInWorkout = true
	a.ToggleSession() // Reuses the login logic
}

func (a *App) UnloadWorkout() {
	a.activeWorkout = nil
	a.isInWorkout = false
	a.trainerService.SetTrainerMode("SIM")
	runtime.EventsEmit(a.ctx, "log", "Workout Unloaded")
}

// ChangeWorkoutIntensity adjusts the global workout intensity.
// delta: value to add or subtract (e.g., +5 or -5).
func (a *App) ChangeWorkoutIntensity(delta int) int {
	currentPct := int(math.Round(a.workoutIntensity * 100))
	newPct := currentPct + delta

	// Safety limits (e.g., min 50%, max 150%)
	if newPct < 50 {
		newPct = 50
	}
	if newPct > 150 {
		newPct = 150
	}

	a.workoutIntensity = float64(newPct) / 100.0

	// Forces immediate target update if in ERG mode
	if a.isInWorkout && a.trainerService != nil {
		// The next gameLoop cycle will pick up the new value,
		// but we can log or emit an event if needed.
	}

	return newPct
}

// ScanTrainers is called by the frontend to search for devices.
func (a *App) ScanTrainers() []domain.BLEDevice {
	if _, isReal := a.trainerService.(*ble.RealService); !isReal {
		a.trainerService = ble.NewRealService()
	}

	if realSvc, ok := a.trainerService.(*ble.RealService); ok {
		devices, err := realSvc.ScanForTrainers()
		if err != nil {
			fmt.Println("[BLE] ScanTrainers error:", err)
			runtime.EventsEmit(a.ctx, "error", err.Error())
			return []domain.BLEDevice{}
		}
		return devices
	}

	return []domain.BLEDevice{}
}

// ScanHeartRate is called by the frontend to search for heart rate monitors.
func (a *App) ScanHeartRate() []domain.BLEDevice {
	if _, isReal := a.trainerService.(*ble.RealService); !isReal {
		a.trainerService = ble.NewRealService()
	}

	if realSvc, ok := a.trainerService.(*ble.RealService); ok {
		devices, err := realSvc.ScanForHR()
		if err != nil {
			fmt.Println("[BLE] ScanHeartRate error:", err)
			runtime.EventsEmit(a.ctx, "error", err.Error())
			return []domain.BLEDevice{}
		}
		return devices
	}

	return []domain.BLEDevice{}
}

func (a *App) GetActivityDetails(filePath string) (fit.ActivityDetails, error) {
	details, err := a.fitService.ParseActivity(filePath)
	if err != nil {
		return fit.ActivityDetails{}, err
	}
	return details, nil
}

func (a *App) GetCareerDashboard() (CareerDashboard, error) {
	activities, err := a.storageService.GetAllActivities()
	if err != nil {
		fmt.Println("Error retrieving history for PMC:", err)
		activities = []domain.Activity{}
	}

	pmcData := fit.CalculatePMC(activities)

	// Build the Decoupling History (Only for rides longer than 1 hour with HR data)
	var decouplingData []DecouplingRecord
	for _, act := range activities {
		if act.Duration >= 3600 && act.AvgHR > 0 {
			decouplingData = append(decouplingData, DecouplingRecord{
				Date:       act.CreatedAt.Format("2006-01-02"),
				Decoupling: act.AerobicDecoupling,
			})
		}
	}

	return CareerDashboard{
		PMC:        pmcData,
		Decoupling: decouplingData,
	}, nil
}

// ========================
// BIKE COMPONENT BINDINGS
// ========================

// GetBikeComponents returns all bike components for the current user.
func (a *App) GetBikeComponents() []domain.BikeComponent {
	components, err := a.storageService.GetComponents()
	if err != nil {
		return []domain.BikeComponent{}
	}
	return components
}

// AddBikeComponent creates a new bike component.
func (a *App) AddBikeComponent(componentType string, brand string, model string, installDate string, expectedLifespanKm float64, notes string) (domain.BikeComponent, error) {
	usageKm := 0.0
	if installDate != "" {
		usageKm = a.calculateHistoricalUsageKm(installDate)
	}

	c := domain.BikeComponent{
		ComponentType:      componentType,
		Brand:              brand,
		Model:              model,
		InstallDate:        installDate,
		ExpectedLifespanKm: expectedLifespanKm,
		CurrentUsageKm:     usageKm,
		WearPercent:        calculateWearPercent(usageKm, expectedLifespanKm),
		Status:             "active",
		Notes:              notes,
		CreatedAt:          time.Now(),
		UpdatedAt:          time.Now(),
	}
	if err := a.storageService.SaveComponent(c); err != nil {
		return domain.BikeComponent{}, err
	}
	return c, nil
}

// UpdateBikeComponent updates an existing bike component.
func (a *App) UpdateBikeComponent(id uint, componentType string, brand string, model string, installDate string, expectedLifespanKm float64, notes string) error {
	c, err := a.storageService.GetComponentByID(id)
	if err != nil {
		return err
	}
	c.ComponentType = componentType
	c.Brand = brand
	c.Model = model
	c.InstallDate = installDate
	c.ExpectedLifespanKm = expectedLifespanKm
	c.Notes = notes
	c.UpdatedAt = time.Now()

	if installDate != "" {
		c.CurrentUsageKm = a.calculateHistoricalUsageKm(installDate)
	}

	c.WearPercent = calculateWearPercent(c.CurrentUsageKm, c.ExpectedLifespanKm)
	return a.storageService.UpdateComponent(c)
}

// ReplaceBikeComponent marks a component as replaced, archives it, and logs the replacement.
func (a *App) ReplaceBikeComponent(id uint, reason string) error {
	c, err := a.storageService.GetComponentByID(id)
	if err != nil {
		return err
	}

	now := time.Now()
	rep := domain.ComponentReplacement{
		ComponentID:    id,
		ReplacedAt:     now,
		Reason:         reason,
		UsageAtReplace: c.CurrentUsageKm,
		Notes:          c.Notes,
	}
	if err := a.storageService.SaveReplacement(rep); err != nil {
		return err
	}

	c.Status = "archived"
	c.ReplacedAt = &now
	c.UpdatedAt = now
	return a.storageService.UpdateComponent(c)
}

// ArchiveBikeComponent sets a component's status to archived.
func (a *App) ArchiveBikeComponent(id uint) error {
	c, err := a.storageService.GetComponentByID(id)
	if err != nil {
		return err
	}
	c.Status = "archived"
	c.UpdatedAt = time.Now()
	return a.storageService.UpdateComponent(c)
}

// DeleteBikeComponent permanently removes a component and its replacement history.
func (a *App) DeleteBikeComponent(id uint) error {
	return a.storageService.DeleteComponent(id)
}

// GetComponentReplacements returns the replacement history for a component.
func (a *App) GetComponentReplacements(componentID uint) []domain.ComponentReplacement {
	reps, err := a.storageService.GetComponentReplacements(componentID)
	if err != nil {
		return []domain.ComponentReplacement{}
	}
	return reps
}

// updateComponentUsage adds distance to all active components and recalculates wear.
func (a *App) updateComponentUsage(distanceKm float64) {
	components, err := a.storageService.GetComponents()
	if err != nil {
		return
	}
	for _, c := range components {
		if c.Status != "active" {
			continue
		}
		c.CurrentUsageKm += distanceKm
		c.WearPercent = calculateWearPercent(c.CurrentUsageKm, c.ExpectedLifespanKm)
		c.UpdatedAt = time.Now()
		a.storageService.UpdateComponent(c)
	}
}

func calculateWearPercent(usageKm, expectedKm float64) float64 {
	if expectedKm <= 0 {
		return 0
	}
	pct := (usageKm / expectedKm) * 100
	if pct > 100 {
		pct = 100
	}
	return math.Round(pct*10) / 10
}

// calculateHistoricalUsageKm sums all activity distances (converted to km) from the install date onward.
func (a *App) calculateHistoricalUsageKm(installDate string) float64 {
	parsed, err := time.Parse("2006-01-02", installDate)
	if err != nil {
		return 0
	}
	if !parsed.Before(time.Now()) {
		return 0
	}

	activities, err := a.storageService.GetAllActivities()
	if err != nil {
		return 0
	}

	var totalMeters float64
	for _, act := range activities {
		if !act.CreatedAt.Before(parsed) {
			totalMeters += act.TotalDistance
		}
	}
	return math.Round(totalMeters/1000*10) / 10
}

// DeleteActivityHistory deletes the workout from the database and removes the .fit file from disk
func (a *App) DeleteActivityHistory(activityID uint) error {
	// 1. Fetch the activity to discover the associated .fit filename
	activity, err := a.storageService.GetActivityByID(activityID)
	if err != nil {
		return fmt.Errorf("activity not found: %v", err)
	}

	// 2. Delete the record from the SQLite database
	err = a.storageService.DeleteActivity(activityID)
	if err != nil {
		return fmt.Errorf("error deleting from database: %v", err)
	}

	// 3. Delete the physical .fit file from the user's disk
	// If the file does not exist (e.g., manually deleted), the function ignores the error
	if activity.Filename != "" {
		_ = os.Remove(activity.Filename)
	}

	return nil
}

// ResetAppState clears any route (GPX) or structured training (ZWO)
// that is loaded into memory, ensuring a blank slate
// when the user switches profiles.
func (a *App) ResetAppState() {
	a.gpxService = gpx.NewService()
	a.workoutService = workout.NewService()
	a.currentRouteName = ""

	// Resets the physics engine to remove any remaining rotational tilt
	if profile, err := a.storageService.GetProfile(); err == nil {
		a.physicsEngine = sim.NewEngine(profile.Weight, profile.BikeWeight)
	} else {
		a.physicsEngine = sim.NewEngine(75.0, 9.0)
	}
}

// =========================
// STRAVA OAUTH2 INTEGRATION
// =========================

// ConnectStrava starts a local HTTP server, opens the browser for authorization,
// captures the callback, and saves the tokens to the active user's profile.
func (a *App) ConnectStrava() (string, error) {
	_ = godotenv.Load()
	clientID := os.Getenv("STRAVA_CLIENT_ID")
	if clientID == "" {
		return "", fmt.Errorf("STRAVA_CLIENT_ID is missing in the .env file")
	}

	// Channels to handle the async web callback
	tokenChan := make(chan *strava.TokenResponse)
	errChan := make(chan error)

	// Create an isolated HTTP router for this specific authorization process
	mux := http.NewServeMux()
	srv := &http.Server{Addr: ":8080", Handler: mux}

	// Define the callback route
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		code := r.URL.Query().Get("code")
		if code == "" {
			errChan <- fmt.Errorf("no authorization code returned from Strava")
			fmt.Fprint(w, "<h2 style='color: red; text-align: center; font-family: sans-serif; margin-top: 50px;'>Error: No code returned. You can close this window.</h2>")
			return
		}

		// Exchange the code for the real tokens
		tokenResp, err := strava.ExchangeToken(code)
		if err != nil {
			errChan <- err
			fmt.Fprint(w, "<h2 style='color: red; text-align: center; font-family: sans-serif; margin-top: 50px;'>Error exchanging token. You can close this window.</h2>")
			return
		}

		htmlSuccess := `
		<!DOCTYPE html>
		<html lang="en">
		<head>
			<meta charset="UTF-8">
			<title>Argus Cyclist - Strava</title>
			<style>
				body { background-color: #121212; color: #ffffff; font-family: 'Segoe UI', Tahoma, Geneva, Verdana, sans-serif; display: flex; align-items: center; justify-content: center; height: 100vh; margin: 0; }
				.container { text-align: center; background: #1e1e1e; padding: 40px; border-radius: 12px; box-shadow: 0 10px 30px rgba(0,0,0,0.5); max-width: 400px; border-top: 5px solid #FC4C02; }
				.icon { font-size: 60px; margin-bottom: 20px; }
				h2 { color: #FC4C02; margin: 0 0 15px 0; font-size: 28px; }
				p { color: #aaaaaa; line-height: 1.5; margin-bottom: 20px; font-size: 16px; }
				.btn-close { display: inline-block; background-color: #333; color: #fff; padding: 10px 20px; border-radius: 6px; text-decoration: none; font-weight: bold; font-size: 14px; }
			</style>
		</head>
		<body>
			<div class="container">
				<div class="icon">🏆</div>
				<h2>Strava Connected!</h2>
				<p>Argus Cyclist has successfully linked to your Strava account.</p>
				<p>You can now safely close this browser tab and return to the app to upload your workouts.</p>
			</div>
		</body>
		</html>
		`

		// Success! Send token to the main thread and update the browser window
		tokenChan <- tokenResp
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, htmlSuccess)
	})

	// Start the server in the background
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errChan <- err
		}
	}()

	// Build the Authorization URL asking for 'activity:write' permission
	authURL := fmt.Sprintf("https://www.strava.com/oauth/authorize?client_id=%s&response_type=code&redirect_uri=http://localhost:8080/callback&scope=activity:write,read", clientID)

	// Open the default OS browser
	runtime.BrowserOpenURL(a.ctx, authURL)

	// Wait for the user to complete the flow in the browser (Timeout after 3 minutes)
	select {
	case token := <-tokenChan:
		// Retrieve current user profile
		profile, err := a.storageService.GetProfile()
		if err != nil {
			srv.Shutdown(context.Background())
			return "", fmt.Errorf("no active profile found to save tokens")
		}

		// Save tokens to the isolated SQLite DB
		profile.StravaAccessToken = token.AccessToken
		profile.StravaRefreshToken = token.RefreshToken
		profile.StravaExpiresAt = token.ExpiresAt

		if err := a.storageService.UpdateProfile(profile); err != nil {
			srv.Shutdown(context.Background())
			return "", fmt.Errorf("failed to save tokens to database: %v", err)
		}

		// Gracefully shut down the temporary server
		srv.Shutdown(context.Background())
		return "ok", nil

	case err := <-errChan:
		srv.Shutdown(context.Background())
		return "", err

	case <-time.After(3 * time.Minute):
		srv.Shutdown(context.Background())
		return "", fmt.Errorf("timeout: waiting for Strava authorization took too long")
	}
}

// IsStravaConnected returns true if the current active profile has a Strava token
func (a *App) IsStravaConnected() bool {
	profile, err := a.storageService.GetProfile()
	if err != nil {
		return false
	}
	return profile.StravaAccessToken != ""
}

// UploadLastWorkoutToStrava finds the most recently generated .fit file
// and uploads it using the active user's Strava token.
func (a *App) UploadLastWorkoutToStrava() (string, error) {
	profile, err := a.storageService.GetProfile()
	if err != nil || profile.StravaAccessToken == "" {
		return "", fmt.Errorf("strava account is not connected")
	}

	if time.Now().Unix() >= profile.StravaExpiresAt {
		fmt.Println("[STRAVA] Token de Acesso Expirado. Renovando automaticamente...")

		newTokens, err := strava.RefreshToken(profile.StravaRefreshToken)
		if err != nil {
			a.DisconnectStrava()
			return "", fmt.Errorf("failed to auto-refresh token: %v", err)
		}

		profile.StravaAccessToken = newTokens.AccessToken
		profile.StravaRefreshToken = newTokens.RefreshToken
		profile.StravaExpiresAt = newTokens.ExpiresAt

		if err := a.storageService.UpdateProfile(profile); err != nil {
			return "", fmt.Errorf("failed to save refreshed token: %v", err)
		}

		fmt.Println("[STRAVA] Token renovado com sucesso!")
	}

	workoutsDir := "workouts"
	files, err := os.ReadDir(workoutsDir)
	if err != nil {
		return "", fmt.Errorf("failed to read workouts directory: %v", err)
	}

	var latestFitFilePath string
	var lastModTime int64 = 0

	for _, file := range files {
		if filepath.Ext(file.Name()) == ".fit" {
			info, err := file.Info()
			if err != nil {
				continue
			}
			if info.ModTime().Unix() > lastModTime {
				lastModTime = info.ModTime().Unix()
				latestFitFilePath = filepath.Join(workoutsDir, file.Name())
			}
		}
	}

	if latestFitFilePath == "" {
		return "", fmt.Errorf("no recent .fit file found to upload")
	}

	err = strava.UploadFitFile(profile.StravaAccessToken, latestFitFilePath)
	if err != nil {
		if strings.Contains(err.Error(), "status 401") {
			fmt.Println("[STRAVA] Access Token invalid (401). Forcing refresh...")
			newTokens, refreshErr := strava.RefreshToken(profile.StravaRefreshToken)
			if refreshErr != nil {
				a.DisconnectStrava()
				return "", fmt.Errorf("failed to refresh token after 401: %v", refreshErr)
			}

			profile.StravaAccessToken = newTokens.AccessToken
			profile.StravaRefreshToken = newTokens.RefreshToken
			profile.StravaExpiresAt = newTokens.ExpiresAt
			if dbErr := a.storageService.UpdateProfile(profile); dbErr != nil {
				return "", fmt.Errorf("failed to save refreshed token: %v", dbErr)
			}

			// Retry upload
			err = strava.UploadFitFile(profile.StravaAccessToken, latestFitFilePath)
			if err != nil {
				return "", err
			}
		} else {
			return "", err
		}
	}

	// Mark the latest activity as uploaded in the database
	latestActivities, err := a.storageService.GetRecentActivities(1)
	if err == nil && len(latestActivities) > 0 {
		a.storageService.UpdateActivityStatus(latestActivities[0].ID, true)
	}

	return "Upload successful", nil
}

// UploadActivityToStrava retrieves a specific historical activity by ID and uploads its .fit file to Strava.
func (a *App) UploadActivityToStrava(activityID uint) (string, error) {
	profile, err := a.storageService.GetProfile()
	if err != nil || profile.StravaAccessToken == "" {
		return "", fmt.Errorf("strava account is not connected")
	}

	// Handle expired tokens dynamically
	if time.Now().Unix() >= profile.StravaExpiresAt {
		fmt.Println("[STRAVA] Access Token Expired. Auto-refreshing...")
		newTokens, err := strava.RefreshToken(profile.StravaRefreshToken)
		if err != nil {
			a.DisconnectStrava()
			return "", fmt.Errorf("failed to auto-refresh token: %v", err)
		}

		profile.StravaAccessToken = newTokens.AccessToken
		profile.StravaRefreshToken = newTokens.RefreshToken
		profile.StravaExpiresAt = newTokens.ExpiresAt

		if err := a.storageService.UpdateProfile(profile); err != nil {
			return "", fmt.Errorf("failed to save refreshed token: %v", err)
		}
	}

	// Retrieve the specific activity from the database
	activity, err := a.storageService.GetActivityByID(activityID)
	if err != nil {
		return "", fmt.Errorf("activity not found: %v", err)
	}

	if activity.Filename == "" {
		return "", fmt.Errorf("no .fit file associated with this activity")
	}

	if activity.UploadedToStrava {
		return "", fmt.Errorf("activity already uploaded to Strava")
	}

	// Upload to Strava API
	err = strava.UploadFitFile(profile.StravaAccessToken, activity.Filename)
	if err != nil {
		if strings.Contains(err.Error(), "status 401") {
			fmt.Println("[STRAVA] Access Token invalid (401). Forcing refresh...")
			newTokens, refreshErr := strava.RefreshToken(profile.StravaRefreshToken)
			if refreshErr != nil {
				a.DisconnectStrava()
				return "", fmt.Errorf("failed to refresh token after 401: %v", refreshErr)
			}

			profile.StravaAccessToken = newTokens.AccessToken
			profile.StravaRefreshToken = newTokens.RefreshToken
			profile.StravaExpiresAt = newTokens.ExpiresAt
			if dbErr := a.storageService.UpdateProfile(profile); dbErr != nil {
				return "", fmt.Errorf("failed to save refreshed token: %v", dbErr)
			}

			// Retry upload
			err = strava.UploadFitFile(profile.StravaAccessToken, activity.Filename)
			if err != nil {
				return "", err
			}
		} else {
			return "", err
		}
	}

	// Mark as uploaded in the local database
	if err := a.storageService.UpdateActivityStatus(activityID, true); err != nil {
		fmt.Printf("Warning: Upload succeeded, but failed to update local status: %v\n", err)
	}

	return "Upload successful", nil
}

// DisconnectStrava clears the user's saved Strava tokens from the database
func (a *App) DisconnectStrava() error {
	err := a.storageService.ClearStravaTokens()
	if err != nil {
		return fmt.Errorf("failed to clear tokens: %v", err)
	}
	return nil
}

// =============
// INTERVALS.ICU
// =============

// SaveIntervalsCredentials stores the user's Intervals.icu athlete ID and API key.
func (a *App) SaveIntervalsCredentials(athleteID, apiKey string) error {
	if strings.TrimSpace(apiKey) == "" {
		return fmt.Errorf("intervals.icu API key is required")
	}

	profile, err := a.storageService.GetProfile()
	if err != nil {
		return fmt.Errorf("no active profile found to save credentials")
	}

	profile.IntervalsAthleteID = strings.TrimSpace(athleteID)
	profile.IntervalsAPIKey = strings.TrimSpace(apiKey)

	return a.storageService.UpdateProfile(profile)
}

// IsIntervalsConnected returns true if the current profile has an Intervals.icu API key.
func (a *App) IsIntervalsConnected() bool {
	profile, err := a.storageService.GetProfile()
	if err != nil {
		return false
	}
	return profile.IntervalsAPIKey != ""
}

// DisconnectIntervals clears the user's saved Intervals.icu credentials.
func (a *App) DisconnectIntervals() error {
	return a.storageService.ClearIntervalsCredentials()
}

// UploadLastWorkoutToIntervals finds the most recently generated .fit file
// and uploads it to the user's Intervals.icu account.
func (a *App) UploadLastWorkoutToIntervals() (string, error) {
	profile, err := a.storageService.GetProfile()
	if err != nil || profile.IntervalsAPIKey == "" {
		return "", fmt.Errorf("intervals.icu account is not connected")
	}

	workoutsDir := "workouts"
	files, err := os.ReadDir(workoutsDir)
	if err != nil {
		return "", fmt.Errorf("failed to read workouts directory: %v", err)
	}

	var latestFitFilePath string
	var lastModTime int64 = 0

	for _, file := range files {
		if filepath.Ext(file.Name()) == ".fit" {
			info, err := file.Info()
			if err != nil {
				continue
			}
			if info.ModTime().Unix() > lastModTime {
				lastModTime = info.ModTime().Unix()
				latestFitFilePath = filepath.Join(workoutsDir, file.Name())
			}
		}
	}

	if latestFitFilePath == "" {
		return "", fmt.Errorf("no recent .fit file found to upload")
	}

	if err := intervals.UploadFitFile(profile.IntervalsAPIKey, latestFitFilePath, ""); err != nil {
		return "", err
	}

	latestActivities, err := a.storageService.GetRecentActivities(1)
	if err == nil && len(latestActivities) > 0 {
		a.storageService.UpdateActivityIntervalsStatus(latestActivities[0].ID, true)
	}

	return "Upload successful", nil
}

// UploadActivityToIntervals uploads a specific historical activity's .fit file to Intervals.icu.
func (a *App) UploadActivityToIntervals(activityID uint) (string, error) {
	profile, err := a.storageService.GetProfile()
	if err != nil || profile.IntervalsAPIKey == "" {
		return "", fmt.Errorf("intervals.icu account is not connected")
	}

	activity, err := a.storageService.GetActivityByID(activityID)
	if err != nil {
		return "", fmt.Errorf("activity not found: %v", err)
	}

	if activity.Filename == "" {
		return "", fmt.Errorf("no .fit file associated with this activity")
	}

	if activity.UploadedToIntervals {
		return "", fmt.Errorf("activity already uploaded to Intervals.icu")
	}

	if err := intervals.UploadFitFile(profile.IntervalsAPIKey, activity.Filename, ""); err != nil {
		return "", err
	}

	if err := a.storageService.UpdateActivityIntervalsStatus(activityID, true); err != nil {
		fmt.Printf("Warning: Upload succeeded, but failed to update local status: %v\n", err)
	}

	return "Upload successful", nil
}

func (a *App) GetFitnessTests() []domain.ActiveWorkout {
	return workout.GetBuiltInAssessments()
}

func (a *App) SetBuiltInWorkout(testType string) string {
	tests := workout.GetBuiltInAssessments()

	for _, t := range tests {
		if t.TestType == testType {
			wo := t
			a.activeWorkout = &wo

			if a.isRecording {
				a.workoutStartTimeOffset = a.sessionActiveTime
				a.isInWorkout = true
			} else {
				a.workoutStartTimeOffset = 0
			}

			runtime.EventsEmit(a.ctx, "workout_loaded", wo)
			return "Loaded"
		}
	}
	return "Not found"
}

// ==========================
// EVENT LEADERBOARD BINDINGS
// ==========================

// SaveEventResult is called by the frontend to persist a challenge result
// (points-based modes such as the Zone Challenge; distance races use SaveRaceResult).
func (a *App) SaveEventResult(riderName string, mode string, score float64, status string) error {
	// Note: We intentionally do NOT save an Activity to the user's personal DB here.
	// Event results are stored exclusively in events_ranking.db via EventRecord
	// to keep event mode completely separate from regular user statistics and history.
	return a.saveEventAttempt(domain.EventRecord{
		RiderName: riderName,
		EventMode: mode,
		Score:     score,
		Status:    status,
	})
}

// saveEventFIT writes the live session to workouts/events and returns its path
// ("" if it could not be written).
func (a *App) saveEventFIT() string {
	os.MkdirAll("workouts/events", os.ModePerm)
	filename := fmt.Sprintf("workouts/events/event_%d.fit", time.Now().UnixNano())
	if err := a.fitService.Save(filename); err != nil {
		fmt.Printf("Failed to generate FIT file for event: %v\n", err)
		return ""
	}
	return filename
}

// GetEventLeaderboard fetches the top N records for a specific mode.
// Simulated attempts are excluded (see GetEventRanking).
func (a *App) GetEventLeaderboard(mode string) []domain.EventRecord {
	return a.GetEventRanking(mode, false)
}

// ResetEventLeaderboard clears the rankings for a mode (or "all").
func (a *App) ResetEventLeaderboard(mode string) error {
	return a.storageService.ResetEventLeaderboard(mode)
}

// GetRaceHistory returns the recent event records for the specified rider.
func (a *App) GetRaceHistory(riderName string) ([]domain.EventRecord, error) {
	return a.storageService.GetRaceHistory(riderName)
}

func (a *App) DeleteEventRecord(id uint) error {
	return a.storageService.DeleteEventRecord(id)
}

// ExportEventRecordsToStrava uploads selected events to Strava.
// DownloadEventRecords merges selected FIT files and lets the user save the result locally.
func (a *App) DownloadEventRecords(recordIDs []uint) (string, error) {
	records, err := a.storageService.GetEventRecordsByID(recordIDs)
	if err != nil || len(records) == 0 {
		return "", fmt.Errorf("no records found to export")
	}

	var fitPaths []string
	for _, rec := range records {
		if rec.Filename != "" {
			fitPaths = append(fitPaths, rec.Filename)
		}
	}

	if len(fitPaths) == 0 {
		return "", fmt.Errorf("selected records have no associated .fit files")
	}

	// Open Save Dialog
	defaultFilename := "merged_workout.fit"
	if len(records) == 1 {
		timestamp := records[0].CreatedAt.Format("2006-01-02_150405")
		defaultFilename = fmt.Sprintf("workout_%s.fit", timestamp)
	}

	savePath, err := runtime.SaveFileDialog(a.ctx, runtime.SaveDialogOptions{
		Title:           "Save FIT File",
		DefaultFilename: defaultFilename,
		Filters: []runtime.FileFilter{
			{DisplayName: "FIT Files (*.fit)", Pattern: "*.fit"},
		},
	})

	if err != nil {
		return "", err
	}
	if savePath == "" {
		return "Cancelled", nil
	}

	if len(fitPaths) == 1 {
		data, err := os.ReadFile(fitPaths[0])
		if err != nil {
			return "", fmt.Errorf("failed to read source file: %v", err)
		}
		if err := os.WriteFile(savePath, data, 0644); err != nil {
			return "", fmt.Errorf("failed to save file: %v", err)
		}
	} else {
		if err := a.fitService.MergeFiles(fitPaths, savePath); err != nil {
			return "", fmt.Errorf("failed to merge files: %v", err)
		}
	}

	return "File saved successfully", nil
}

// =================
// AI COACH BINDINGS
// =================

// AIChatResult represents the response returned to the frontend after an AI chat call.
type AIChatResult struct {
	Response         string `json:"response"`
	MessageID        uint   `json:"message_id"`
	HasWorkout       bool   `json:"has_workout"`
	WorkoutName      string `json:"workout_name,omitempty"`
	WorkoutJSON      string `json:"workout_json,omitempty"`
	SavedWorkoutPath string `json:"saved_workout_path,omitempty"`
}

// AICheckConnection returns true if the Ollama server is reachable.
func (a *App) AICheckConnection() bool {
	return a.aiService.CheckConnection()
}

// AIListModels returns the list of available Ollama models.
func (a *App) AIListModels() ([]string, error) {
	return a.aiService.ListModels()
}

// AIGetActiveModel returns the first available model name from Ollama.
func (a *App) AIGetActiveModel() string {
	return a.aiService.GetActiveModel()
}

// AIGetDefaultModel returns the user's saved model preference.
func (a *App) AIGetDefaultModel() string {
	profile, err := a.storageService.GetProfile()
	if err != nil {
		return ""
	}
	return profile.AIModel
}

// AISetDefaultModel saves the user's model preference.
func (a *App) AISetDefaultModel(model string) error {
	profile, err := a.storageService.GetProfile()
	if err != nil {
		return err
	}
	profile.AIModel = model
	return a.storageService.UpdateProfile(profile)
}

// AINewConversation creates a new AI conversation and returns it.
func (a *App) AINewConversation(title string, model string) (domain.AIConversation, error) {
	if model == "" {
		model = a.AIGetDefaultModel()
	}
	if model == "" {
		model = a.aiService.GetActiveModel()
	}
	if model == "" {
		model = "qwen2.5:3b"
	}
	return a.storageService.AINewConversation(title, model)
}

// AIListConversations returns all AI conversations.
func (a *App) AIListConversations() ([]domain.AIConversation, error) {
	return a.storageService.AIListConversations()
}

// AIGetConversation returns a conversation with its messages.
func (a *App) AIGetConversation(id uint) (domain.AIConversation, error) {
	return a.storageService.AIGetConversation(id)
}

// AIDeleteConversation deletes an AI conversation and its messages.
func (a *App) AIDeleteConversation(id uint) error {
	return a.storageService.AIDeleteConversation(id)
}

// AIRenameConversation renames an AI conversation.
func (a *App) AIRenameConversation(id uint, title string) error {
	return a.storageService.AIUpdateConversation(id, title, time.Now())
}

// AIChat sends a user message to the AI coach within a conversation and returns the response.
func (a *App) AIChat(conversationID uint, message string) (AIChatResult, error) {
	conv, err := a.storageService.AIGetConversation(conversationID)
	if err != nil {
		return AIChatResult{}, fmt.Errorf("conversation not found: %w", err)
	}

	profile, err := a.storageService.GetProfile()
	if err != nil {
		profile = domain.UserProfile{Name: "Ciclista", FTP: 200, Weight: 75, Level: 1}
	}

	recentActivities, _ := a.storageService.GetRecentActivities(10)
	totalActivities := a.storageService.GetActivityCount()
	totalKm := a.storageService.GetTotalDistance() / 1000.0
	totalHours := float64(a.storageService.GetTotalDuration()) / 3600.0
	systemPrompt := ai.BuildSystemPrompt(profile, recentActivities, totalActivities, totalKm, totalHours)

	history, err := a.storageService.AIGetMessages(conversationID)
	if err != nil {
		history = []domain.AIMessage{}
	}

	userMsg := domain.AIMessage{
		ConversationID: conversationID,
		Role:           "user",
		Content:        message,
		CreatedAt:      time.Now(),
	}
	if err := a.storageService.AISaveMessage(&userMsg); err != nil {
		return AIChatResult{}, fmt.Errorf("failed to save user message: %w", err)
	}

	ollamaMessages := []ai.OllamaMessage{
		{Role: "system", Content: systemPrompt},
	}
	// Keep only the last 3 exchanges (6 messages) to limit context size
	start := 0
	if len(history) > 6 {
		start = len(history) - 6
	}
	for _, h := range history[start:] {
		ollamaMessages = append(ollamaMessages, ai.OllamaMessage{Role: h.Role, Content: h.Content})
	}
	ollamaMessages = append(ollamaMessages, ai.OllamaMessage{Role: "user", Content: message})

	modelToUse := conv.Model
	if modelToUse == "" {
		modelToUse = a.AIGetDefaultModel()
	}
	if modelToUse == "" {
		modelToUse = a.aiService.GetActiveModel()
	}
	resp, err := a.aiService.Chat(modelToUse, ollamaMessages)
	if err != nil {
		return AIChatResult{}, fmt.Errorf("AI request failed: %w", err)
	}

	cleanContent := stripJSONComments(resp.Message.Content)

	var structured ai.AIStructuredResponse
	hasWorkout := false
	workoutName := ""
	workoutJSON := ""
	content := cleanContent

	if err := json.Unmarshal([]byte(content), &structured); err == nil {
		if structured.Workout != nil {
			hasWorkout = true
			workoutName = structured.Workout.Name
			if wj, err := json.Marshal(structured.Workout); err == nil {
				workoutJSON = string(wj)
			}
		}
	} else {
		if start := strings.Index(content, "```json"); start >= 0 {
			start += 7
			if end := strings.Index(content[start:], "```"); end >= 0 {
				content = strings.TrimSpace(content[start : start+end])
				if err := json.Unmarshal([]byte(content), &structured); err == nil {
					if structured.Workout != nil {
						hasWorkout = true
						workoutName = structured.Workout.Name
						if wj, err := json.Marshal(structured.Workout); err == nil {
							workoutJSON = string(wj)
						}
					}
				}
			}
		}
		if structured.Response == "" {
			if braceStart := strings.Index(content, "{"); braceStart >= 0 {
				if braceEnd := strings.LastIndex(content, "}"); braceEnd > braceStart {
					jsonPart := content[braceStart : braceEnd+1]
					var temp ai.AIStructuredResponse
					if err := json.Unmarshal([]byte(jsonPart), &temp); err == nil {
						structured = temp
						if structured.Workout != nil {
							hasWorkout = true
							workoutName = structured.Workout.Name
						}
						content = strings.TrimSpace(content[:braceStart] + content[braceEnd+1:])
					}
				}
			}
		}
	}

	// Normalize power values: if model output absolute watts instead of decimals, convert them
	if hasWorkout && structured.Workout != nil {
		normalizeWorkoutPower(structured.Workout, float64(profile.FTP))
		workoutName = structured.Workout.Name
		if wj, err := json.Marshal(structured.Workout); err == nil {
			workoutJSON = string(wj)
		}
		// Debug: log total duration of parsed segments
		totalSec := 0
		for _, s := range structured.Workout.Segments {
			if s.Type == "IntervalsT" {
				rep := 1
				if s.Repeat != nil {
					rep = *s.Repeat
				}
				onD := 0
				if s.OnDuration != nil {
					onD = *s.OnDuration
				}
				offD := 0
				if s.OffDuration != nil {
					offD = *s.OffDuration
				}
				totalSec += rep * (onD + offD)
			} else {
				totalSec += s.Duration
			}
		}
		fmt.Printf("[AI] workout total duration: %ds (%.1f min)\n", totalSec, float64(totalSec)/60.0)
	}

	displayResponse := structured.Response
	if displayResponse == "" {
		displayResponse = content
	}

	aiMsg := domain.AIMessage{
		ConversationID: conversationID,
		Role:           "assistant",
		Content:        displayResponse,
		HasWorkout:     hasWorkout,
		WorkoutJSON:    workoutJSON,
		CreatedAt:      time.Now(),
	}
	if err := a.storageService.AISaveMessage(&aiMsg); err != nil {
		return AIChatResult{}, fmt.Errorf("failed to save AI message: %w", err)
	}

	if err := a.storageService.AIUpdateConversation(conversationID, conv.Title, time.Now()); err != nil {
		fmt.Printf("[AI] failed to update conversation timestamp: %v\n", err)
	}

	savedWorkoutPath := ""
	if hasWorkout && workoutJSON != "" {
		var plan ai.AIWorkoutPlan
		if err := json.Unmarshal([]byte(workoutJSON), &plan); err == nil {
			if path, err := a.saveWorkoutZWO(plan); err == nil {
				savedWorkoutPath = path
				fmt.Printf("[AI] ZWO auto-saved: %s\n", path)
			} else {
				fmt.Printf("[AI] saveWorkoutZWO error: %v\n", err)
			}
		} else {
			fmt.Printf("[AI] failed to unmarshal workout for ZWO: %v\n  JSON: %s\n", err, workoutJSON)
		}
	} else {
		fmt.Printf("[AI] auto-save skipped: hasWorkout=%v, workoutJSON=%q\n", hasWorkout, workoutJSON)
	}

	return AIChatResult{
		Response:         displayResponse,
		MessageID:        aiMsg.ID,
		HasWorkout:       hasWorkout,
		WorkoutName:      workoutName,
		WorkoutJSON:      workoutJSON,
		SavedWorkoutPath: savedWorkoutPath,
	}, nil
}

// saveWorkoutZWO generates a ZWO file from a workout plan and loads it into the trainer.
func (a *App) saveWorkoutZWO(plan ai.AIWorkoutPlan) (string, error) {
	zwoXML, err := generateZWOXML(plan)
	if err != nil {
		return "", fmt.Errorf("failed to generate ZWO: %w", err)
	}

	safeName := strings.ReplaceAll(plan.Name, " ", "_")
	safeName = strings.ReplaceAll(safeName, "/", "_")
	filename := fmt.Sprintf("workouts/ai_%s.zwo", safeName)

	os.MkdirAll("workouts", 0755)
	if err := os.WriteFile(filename, []byte(zwoXML), 0644); err != nil {
		return "", fmt.Errorf("failed to write ZWO file: %w", err)
	}

	wo, err := a.workoutService.LoadZWO(filename)
	if err != nil {
		return filename, nil
	}

	a.activeWorkout = wo
	if a.isRecording {
		a.workoutStartTimeOffset = a.sessionActiveTime
		a.isInWorkout = true
	} else {
		a.workoutStartTimeOffset = 0
	}

	runtime.EventsEmit(a.ctx, "workout_loaded", wo)
	return filename, nil
}

// AISaveWorkoutAsZWO saves an AI-generated workout from a message as a ZWO file and loads it.
func (a *App) AISaveWorkoutAsZWO(messageID uint) (string, error) {
	msg, err := a.storageService.AIGetMessageByID(messageID)
	if err != nil {
		return "", fmt.Errorf("message not found: %w", err)
	}

	if !msg.HasWorkout || msg.WorkoutJSON == "" {
		return "", fmt.Errorf("this message has no associated workout")
	}

	var plan ai.AIWorkoutPlan
	if err := json.Unmarshal([]byte(msg.WorkoutJSON), &plan); err != nil {
		return "", fmt.Errorf("failed to parse workout data: %w", err)
	}

	return a.saveWorkoutZWO(plan)
}

// generateZWOXML converts an AIWorkoutPlan to ZWO XML format.
func generateZWOXML(plan ai.AIWorkoutPlan) (string, error) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(fmt.Sprintf("<workout_file>\n\t<name>%s</name>\n", plan.Name))
	fmt.Fprintf(&b, "\t<description>Generated by Argus Cyclist AI Coach</description>\n")
	b.WriteString("\t<author>AI Coach</author>\n\t<workout>\n")

	for _, seg := range plan.Segments {
		switch seg.Type {
		case "Warmup", "Cooldown", "Ramp":
			powerLow := 0.5
			powerHigh := 0.7
			if seg.PowerLow != nil {
				powerLow = *seg.PowerLow
			}
			if seg.PowerHigh != nil {
				powerHigh = *seg.PowerHigh
			}
			b.WriteString(fmt.Sprintf("\t\t<%s Duration=\"%d\" PowerLow=\"%.2f\" PowerHigh=\"%.2f\" />\n",
				seg.Type, seg.Duration, powerLow, powerHigh))
		case "SteadyState", "FreeRide":
			power := 0.75
			if seg.Power != nil {
				power = *seg.Power
			}
			b.WriteString(fmt.Sprintf("\t\t<%s Duration=\"%d\" Power=\"%.2f\" />\n",
				seg.Type, seg.Duration, power))
		case "IntervalsT":
			repeat := 3
			onDuration := 60
			onPower := 1.1
			offDuration := 120
			offPower := 0.5
			if seg.Repeat != nil {
				repeat = *seg.Repeat
			}
			if seg.OnDuration != nil {
				onDuration = *seg.OnDuration
			}
			if seg.OnPower != nil {
				onPower = *seg.OnPower
			}
			if seg.OffDuration != nil {
				offDuration = *seg.OffDuration
			}
			if seg.OffPower != nil {
				offPower = *seg.OffPower
			}
			b.WriteString(fmt.Sprintf("\t\t<IntervalsT Repeat=\"%d\" OnDuration=\"%d\" OnPower=\"%.2f\" OffDuration=\"%d\" OffPower=\"%.2f\" />\n",
				repeat, onDuration, onPower, offDuration, offPower))
		default:
			b.WriteString(fmt.Sprintf("\t\t<!-- Unknown segment type: %s, Duration=%d -->\n", seg.Type, seg.Duration))
		}
	}

	b.WriteString("\t</workout>\n</workout_file>\n")
	return b.String(), nil
}

// stripJSONComments removes # comments from model output that isn't valid JSON.
func stripJSONComments(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	for _, line := range lines {
		inStr := false
		for i := 0; i < len(line); i++ {
			if line[i] == '"' && (i == 0 || line[i-1] != '\\') {
				inStr = !inStr
			}
			if line[i] == '#' && !inStr {
				out = append(out, line[:i])
				goto next
			}
		}
		out = append(out, line)
	next:
	}
	return strings.Join(out, "\n")
}

// normalizeWorkoutPower converts absolute watt values (>5) to decimal percentages of FTP.
func normalizeWorkoutPower(plan *ai.AIWorkoutPlan, ftp float64) {
	if ftp <= 0 {
		return
	}
	for i := range plan.Segments {
		s := &plan.Segments[i]
		if s.Power != nil && *s.Power > 5 {
			v := *s.Power / ftp
			s.Power = &v
		}
		if s.PowerLow != nil && *s.PowerLow > 5 {
			v := *s.PowerLow / ftp
			s.PowerLow = &v
		}
		if s.PowerHigh != nil && *s.PowerHigh > 5 {
			v := *s.PowerHigh / ftp
			s.PowerHigh = &v
		}
		if s.OnPower != nil && *s.OnPower > 5 {
			v := *s.OnPower / ftp
			s.OnPower = &v
		}
		if s.OffPower != nil && *s.OffPower > 5 {
			v := *s.OffPower / ftp
			s.OffPower = &v
		}
	}
}
