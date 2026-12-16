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
	"argus-cyclist/internal/domain"
	"argus-cyclist/internal/service/ble/fec"
	"argus-cyclist/internal/service/ble/thinkrider"
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"time"

	"tinygo.org/x/bluetooth"
)

// UUIDs
var (
	ServiceCyclingPower = bluetooth.ServiceUUIDCyclingPower
	ServiceFitnessMach  = bluetooth.New16BitUUID(0x1826) // FTMS
	ServiceHeartRate    = bluetooth.ServiceUUIDHeartRate
	ServiceFEC          = bluetooth.New16BitUUID(0xFEC1) // ANT+ FE-C over BLE (Simplified)

	CharCyclingPowerMeasure = bluetooth.CharacteristicUUIDCyclingPowerMeasurement
	CharHeartRateMeasure    = bluetooth.CharacteristicUUIDHeartRateMeasurement
	CharControlPoint        = bluetooth.New16BitUUID(0x2A66) // Cycling Power Control Point
	CharFTMSControl         = bluetooth.New16BitUUID(0x2AD9) // FTMS Control Point

	// FEC Specific
	CharFECRead  = bluetooth.New16BitUUID(0xFEC2)
	CharFECWrite = bluetooth.New16BitUUID(0xFEC3)

	// ThinkRider vendor gear channel (service 0xFD00)
	CharThinkRiderGearNotify = bluetooth.New16BitUUID(thinkrider.NotifyUUID16)
	CharThinkRiderGearWrite  = bluetooth.New16BitUUID(thinkrider.WriteUUID16)
)

var (
	ServiceFEC128, _   = bluetooth.ParseUUID("6e40fec1-b5a3-f393-e0a9-e50e24dcca9e")
	CharFECRead128, _  = bluetooth.ParseUUID("6e40fec2-b5a3-f393-e0a9-e50e24dcca9e")
	CharFECWrite128, _ = bluetooth.ParseUUID("6e40fec3-b5a3-f393-e0a9-e50e24dcca9e")
)

type RealService struct {
	adapter *bluetooth.Adapter
	enabled bool
	enableM sync.Mutex

	// scanMu serializes scans: BlueZ runs one discovery per adapter, and a
	// background reconnect may need to scan while the user presses "Scan".
	scanMu sync.Mutex

	// links reports connections dropped by the device or by the radio.
	links *linkWatcher

	// linkMu guards the connection state below.
	linkMu            sync.Mutex
	trainerDevice     *bluetooth.Device
	hrDevice          *bluetooth.Device
	trainerAddr       string
	hrAddr            string
	trainerSubscribed bool // Prevents registering the same connection twice
	hrSubscribed      bool
	// dataChan is the telemetry channel from the last SubscribeStats; a
	// restored link is subscribed to it again so the session keeps flowing.
	dataChan        chan domain.Telemetry
	reconnectCancel map[domain.LinkDevice]context.CancelFunc
	linkHandler     func(domain.LinkDevice, domain.LinkState)
	gearHandler     func(domain.TrainerGear)

	lastCrankRevs  uint16
	lastCrankTime  uint16
	firstCrankRead bool

	// controlMutex guards the trainer control state below.
	controlMutex     sync.Mutex
	isFEC            bool
	currentMode      string // "SIM" or "ERG"
	targetPower      float64
	targetGrade      float64
	trainerPointChar *bluetooth.DeviceCharacteristic
	fecWriteChar     *bluetooth.DeviceCharacteristic
	isReady          bool
	// controlCancel stops the FE-C control loop of the current connection.
	controlCancel context.CancelFunc
}

const (
	connectScanTimeout   = 15 * time.Second
	reconnectScanTimeout = 10 * time.Second
	reconnectMaxBackoff  = 10 * time.Second
)

var errDeviceNotFound = errors.New("device not found in the area")

func (s *RealService) enableAdapter() error {
	s.enableM.Lock()
	defer s.enableM.Unlock()
	if s.enabled {
		return nil
	}
	if err := s.adapter.Enable(); err != nil {
		return err
	}
	s.enabled = true
	return nil
}

func bleDebugEnabled() bool {
	v := os.Getenv("ARGUS_BLE_DEBUG")
	if v == "0" || v == "false" || v == "FALSE" || v == "no" || v == "NO" {
		return false
	}
	// Default to verbose logs on Windows, where discovery issues are common and
	// errors are otherwise hard to diagnose for end users.
	if runtime.GOOS == "windows" && v == "" {
		return true
	}
	return v == "1" || v == "true" || v == "TRUE" || v == "yes" || v == "YES"
}

func scanDisplayName(result bluetooth.ScanResult) string {
	if n := result.LocalName(); n != "" {
		return n
	}
	// No Windows, LocalName frequently comes empty for BLE advertisements.
	// Returning the address avoids dropping valid devices from the UI list.
	return result.Address.String()
}

func NewRealService() domain.TrainerService {
	return &RealService{
		adapter:         bluetooth.DefaultAdapter,
		links:           defaultLinkWatcher(),
		firstCrankRead:  true,
		currentMode:     "SIM",
		reconnectCancel: make(map[domain.LinkDevice]context.CancelFunc),
	}
}

// SetLinkHandler registers the callback for dropped and restored links.
func (s *RealService) SetLinkHandler(handler func(domain.LinkDevice, domain.LinkState)) {
	s.linkMu.Lock()
	s.linkHandler = handler
	s.linkMu.Unlock()
}

// SetGearHandler registers the callback for the shifter gear of trainers that
// report it (ThinkRider). It is called on connect and on every shift.
func (s *RealService) SetGearHandler(handler func(domain.TrainerGear)) {
	s.linkMu.Lock()
	s.gearHandler = handler
	s.linkMu.Unlock()
}

// emitGear forwards a gear frame from the trainer to the registered handler.
func (s *RealService) emitGear(buf []byte) {
	gear, ok := thinkrider.ParseGear(buf)
	if !ok {
		return
	}
	s.linkMu.Lock()
	handler := s.gearHandler
	s.linkMu.Unlock()
	if handler != nil {
		handler(domain.TrainerGear{Current: gear.Current, ShiftInterval: gear.ShiftInterval})
	}
}

// findDevice scans until the device with macAddress advertises, the timeout
// expires or ctx is cancelled.
func (s *RealService) findDevice(ctx context.Context, macAddress string, timeout time.Duration) (bluetooth.ScanResult, error) {
	s.scanMu.Lock()
	defer s.scanMu.Unlock()

	target := normalizeAddr(macAddress)
	found := make(chan bluetooth.ScanResult, 1)
	scanDone := make(chan error, 1)

	go func() {
		scanDone <- s.adapter.Scan(func(adapter *bluetooth.Adapter, result bluetooth.ScanResult) {
			if normalizeAddr(result.Address.String()) == target {
				adapter.StopScan()
				select {
				case found <- result:
				default:
				}
			}
		})
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case result := <-found:
		s.waitScanEnd(scanDone)
		return result, nil
	case err := <-scanDone:
		// The scan can end right after delivering the device.
		select {
		case result := <-found:
			return result, nil
		default:
		}
		if err == nil {
			err = errDeviceNotFound
		}
		return bluetooth.ScanResult{}, fmt.Errorf("scan error: %w", err)
	case <-timer.C:
		s.adapter.StopScan()
		s.waitScanEnd(scanDone)
		return bluetooth.ScanResult{}, errDeviceNotFound
	case <-ctx.Done():
		s.adapter.StopScan()
		s.waitScanEnd(scanDone)
		return bluetooth.ScanResult{}, ctx.Err()
	}
}

// waitScanEnd waits for Scan to return so the next scan does not overlap it.
func (s *RealService) waitScanEnd(scanDone <-chan error) {
	select {
	case <-scanDone:
	case <-time.After(2 * time.Second):
		// StopScan may have run before Scan started; stop it again.
		s.adapter.StopScan()
		fmt.Println("[BLE] Warning: scan did not terminate 2s after StopScan")
	}
}

func (s *RealService) ConnectTrainer(macAddress string, onStatus func(string, string)) error {
	if err := s.enableAdapter(); err != nil {
		return fmt.Errorf("bluetooth error: %w", err)
	}

	onStatus("SCAN_TRAINER", "Searching for selected Trainer...")
	fmt.Printf("Looking for the device: %s\n", macAddress)

	result, err := s.findDevice(context.Background(), macAddress, connectScanTimeout)
	if err != nil {
		if errors.Is(err, errDeviceNotFound) {
			return fmt.Errorf("Timeout: trainer not found in the area")
		}
		return err
	}

	onStatus("CONNECTING_TRAINER", "Connecting to: "+result.LocalName())
	device, err := s.adapter.Connect(result.Address, bluetooth.ConnectionParams{})
	if err != nil {
		return fmt.Errorf("connection error: %w", err)
	}
	s.attach(domain.LinkDeviceTrainer, macAddress, device)

	fmt.Println("[BLE] Trainer Connected.")
	onStatus("TRAINER_CONNECTED", "Trainer Connected")
	return nil
}

func (s *RealService) ConnectHR(macAddress string, onStatus func(string, string)) error {
	if err := s.enableAdapter(); err != nil {
		return fmt.Errorf("bluetooth error: %w", err)
	}

	onStatus("SCAN_HR", "Searching for selected HR...")
	fmt.Printf("Looking for the HR: %s\n", macAddress)

	result, err := s.findDevice(context.Background(), macAddress, connectScanTimeout)
	if err != nil {
		if errors.Is(err, errDeviceNotFound) {
			return fmt.Errorf("Timeout: HR not found in the area.")
		}
		return err
	}

	onStatus("CONNECTING_HR", "Connecting HR: "+result.LocalName())
	device, err := s.adapter.Connect(result.Address, bluetooth.ConnectionParams{})
	if err != nil {
		return fmt.Errorf("HR connection error: %w", err)
	}
	s.attach(domain.LinkDeviceHR, macAddress, device)

	fmt.Println("[BLE] HR Connected.")
	onStatus("HR_CONNECTED", "HR Connected: "+result.LocalName())
	return nil
}

// attach stores a fresh connection and starts watching it for drops.
func (s *RealService) attach(role domain.LinkDevice, macAddress string, device bluetooth.Device) {
	s.linkMu.Lock()
	s.setDeviceLocked(role, macAddress, device, false)
	s.linkMu.Unlock()
	s.watchLink(role, macAddress)
}

// setDeviceLocked stores a connection; subscribed marks one the caller
// subscribes right away. The caller holds linkMu.
func (s *RealService) setDeviceLocked(role domain.LinkDevice, macAddress string, device bluetooth.Device, subscribed bool) {
	ptr := new(bluetooth.Device)
	*ptr = device
	if role == domain.LinkDeviceTrainer {
		s.trainerDevice = ptr
		s.trainerAddr = macAddress
		s.trainerSubscribed = subscribed
		s.firstCrankRead = true
	} else {
		s.hrDevice = ptr
		s.hrAddr = macAddress
		s.hrSubscribed = subscribed
	}
}

func (s *RealService) watchLink(role domain.LinkDevice, macAddress string) {
	s.links.watch(macAddress, func() { s.onLinkLost(role, macAddress) })
}

func (s *RealService) SubscribeStats(dataChan chan domain.Telemetry) error {
	s.linkMu.Lock()
	s.dataChan = dataChan
	trainer, hr := s.trainerDevice, s.hrDevice
	reconnecting := len(s.reconnectCancel) > 0
	subscribeTrainer := trainer != nil && !s.trainerSubscribed
	subscribeHR := hr != nil && !s.hrSubscribed
	if subscribeTrainer {
		s.trainerSubscribed = true
	}
	if subscribeHR {
		s.hrSubscribed = true
	}
	s.linkMu.Unlock()

	// A device that is reconnecting is subscribed as soon as its link is back.
	if trainer == nil && hr == nil && !reconnecting {
		return fmt.Errorf("no device connected")
	}

	go func() {
		if subscribeTrainer {
			s.subscribeTrainer(trainer, dataChan)
		}
		if subscribeHR {
			s.subscribeHR(hr, dataChan)
		}
	}()
	return nil
}

// subscribeTrainer discovers the trainer services of one connection and
// enables its telemetry notifications and control points.
func (s *RealService) subscribeTrainer(device *bluetooth.Device, dataChan chan domain.Telemetry) {
	var gearNotify bool
	var gearWrite *bluetooth.DeviceCharacteristic

	services, _ := device.DiscoverServices(nil)
	for _, service := range services {
		chars, _ := service.DiscoverCharacteristics(nil)
		for _, char := range chars {
			uuid := char.UUID()

			// FEC Data (Notify)
			if uuid == CharFECRead || uuid == CharFECRead128 {
				s.controlMutex.Lock()
				s.isFEC = true
				s.controlMutex.Unlock()
				char.EnableNotifications(func(buf []byte) {
					p, c := fec.DecodeTrainerData(buf)
					if p != -1 {
						select {
						case dataChan <- domain.Telemetry{
							Power: p, Cadence: c, HeartRate: 0, Timestamp: time.Now(),
						}:
						default:
						}
					}
				})
			}

			// FEC Control (Write)
			if uuid == CharFECWrite || uuid == CharFECWrite128 {
				c := char
				s.controlMutex.Lock()
				s.fecWriteChar = &c
				s.controlMutex.Unlock()
				fmt.Println("[BLE] FEC Control Point Found.")

				// Auuki initialization sequence
				go s.initializeFEC(&c)
			}

			// Standard Power + Cadence
			if uuid == CharCyclingPowerMeasure {
				char.EnableNotifications(func(buf []byte) {
					p, c := s.parseCyclingPower(buf)
					select {
					case dataChan <- domain.Telemetry{
						Power: p, Cadence: c, HeartRate: 0, Timestamp: time.Now(),
					}:
					default:
					}
				})
			}

			// FTMS/CP Controls
			if uuid == CharControlPoint || uuid == CharFTMSControl {
				c := char
				s.controlMutex.Lock()
				s.trainerPointChar = &c
				s.controlMutex.Unlock()
				c.WriteWithoutResponse([]byte{0x00})
			}

			// ThinkRider shifter gear: replies and per-shift pushes
			if uuid == CharThinkRiderGearNotify {
				if err := char.EnableNotifications(s.emitGear); err == nil {
					gearNotify = true
				} else {
					fmt.Printf("[BLE] ThinkRider gear notify failed: %v\n", err)
				}
			}
			if uuid == CharThinkRiderGearWrite {
				c := char
				gearWrite = &c
			}
		}
	}

	// The trainer only pushes the gear when it changes, so ask for the current
	// one once the notifications are on. The query does not touch resistance.
	if gearNotify && gearWrite != nil {
		fmt.Println("[BLE] ThinkRider gear channel found. Querying current gear...")
		if _, err := gearWrite.WriteWithoutResponse(thinkrider.GearQuery()); err != nil {
			fmt.Printf("[BLE] ThinkRider gear query failed: %v\n", err)
		}
	}
}

// subscribeHR enables the heart rate notifications of one connection.
func (s *RealService) subscribeHR(device *bluetooth.Device, dataChan chan domain.Telemetry) {
	services, _ := device.DiscoverServices(nil)
	for _, service := range services {
		chars, _ := service.DiscoverCharacteristics(nil)
		for _, char := range chars {
			if char.UUID() == CharHeartRateMeasure {
				char.EnableNotifications(func(buf []byte) {
					hr := parseHR(buf)
					select {
					case dataChan <- domain.Telemetry{
						Power: -1, HeartRate: hr, Timestamp: time.Now(),
					}:
					default:
					}
				})
			}
		}
	}
}

// restartControl stops the control loop of the previous connection and returns
// the context for the next one.
func (s *RealService) restartControl() context.Context {
	s.controlMutex.Lock()
	defer s.controlMutex.Unlock()
	if s.controlCancel != nil {
		s.controlCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.controlCancel = cancel
	return ctx
}

// resetControl drops every handle of the current trainer connection. Targets
// and mode are kept so they can be applied again after a reconnect.
func (s *RealService) resetControl() {
	s.controlMutex.Lock()
	defer s.controlMutex.Unlock()
	if s.controlCancel != nil {
		s.controlCancel()
		s.controlCancel = nil
	}
	s.fecWriteChar = nil
	s.trainerPointChar = nil
	s.isReady = false
	s.isFEC = false
}

func (s *RealService) initializeFEC(char *bluetooth.DeviceCharacteristic) {
	ctx := s.restartControl()
	fmt.Println("[BLE] Initializing FEC Protocol...")

	// 1. User Configuration (Page 55)
	if !sleepCtx(ctx, time.Second) {
		return
	}
	char.WriteWithoutResponse(fec.EncodeUserConfig(75.0, 10.0))
	fmt.Println("[BLE] FEC Step 1: User Config Sent.")

	if !sleepCtx(ctx, time.Second) {
		return
	}
	char.WriteWithoutResponse(fec.EncodeWindResistance())
	fmt.Println("[BLE] FEC Step 2: Wind Resistance Sent.")

	s.controlMutex.Lock()
	if ctx.Err() != nil {
		s.controlMutex.Unlock()
		return
	}
	s.isReady = true
	s.controlMutex.Unlock()
	fmt.Println("[BLE] FEC Protocol Ready.")

	go s.runControlLoop(ctx)
}

// sleepCtx waits for d and reports false if ctx was cancelled first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// runControlLoop resends the FE-C target every second until ctx is cancelled.
func (s *RealService) runControlLoop(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.controlMutex.Lock()
			char := s.fecWriteChar
			var msg []byte
			if char != nil && s.isReady {
				if s.currentMode == "ERG" {
					msg = fec.EncodeTargetPower(s.targetPower)
				} else {
					msg = fec.EncodeTrackResistance(s.targetGrade)
				}
			}
			s.controlMutex.Unlock()

			if msg != nil {
				char.WriteWithoutResponse(msg)
			}
		}
	}
}

// restoreTargets sends the last grade or power again after a reconnect. FE-C
// trainers do not need it: their control loop resends the target every second.
func (s *RealService) restoreTargets() {
	s.controlMutex.Lock()
	isFEC, mode := s.isFEC, s.currentMode
	grade, power := s.targetGrade, s.targetPower
	s.controlMutex.Unlock()

	if isFEC {
		return
	}
	if mode == "ERG" {
		s.SetPower(power)
	} else {
		s.SetGrade(grade)
	}
}

// onLinkLost runs when the OS reports that a watched device dropped. It clears
// the dead connection and starts reconnecting in the background.
func (s *RealService) onLinkLost(role domain.LinkDevice, macAddress string) {
	s.linkMu.Lock()
	if role == domain.LinkDeviceTrainer {
		if s.trainerDevice == nil || s.trainerAddr != macAddress {
			s.linkMu.Unlock()
			return
		}
		s.trainerDevice = nil
		s.trainerSubscribed = false
	} else {
		if s.hrDevice == nil || s.hrAddr != macAddress {
			s.linkMu.Unlock()
			return
		}
		s.hrDevice = nil
		s.hrSubscribed = false
	}
	if _, running := s.reconnectCancel[role]; running {
		s.linkMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.reconnectCancel[role] = cancel
	handler := s.linkHandler
	s.linkMu.Unlock()

	if role == domain.LinkDeviceTrainer {
		s.resetControl()
	}
	fmt.Printf("[BLE] %s link lost (%s). Reconnecting...\n", role, macAddress)
	if handler != nil {
		handler(role, domain.LinkLost)
	}
	go s.reconnectLoop(ctx, role, macAddress)
}

// reconnectLoop retries with exponential backoff until the link is back or
// the user disconnects (which cancels ctx).
func (s *RealService) reconnectLoop(ctx context.Context, role domain.LinkDevice, macAddress string) {
	backoff := time.Second
	for attempt := 1; ; attempt++ {
		err := s.reconnectOnce(ctx, role, macAddress)
		if err == nil {
			fmt.Printf("[BLE] %s link restored after %d attempt(s).\n", role, attempt)
			return
		}
		if ctx.Err() != nil {
			return
		}
		fmt.Printf("[BLE] %s reconnect attempt %d failed: %v\n", role, attempt, err)
		if !sleepCtx(ctx, backoff) {
			return
		}
		backoff = min(backoff*2, reconnectMaxBackoff)
	}
}

func (s *RealService) reconnectOnce(ctx context.Context, role domain.LinkDevice, macAddress string) error {
	result, err := s.findDevice(ctx, macAddress, reconnectScanTimeout)
	if err != nil {
		return err
	}
	device, err := s.adapter.Connect(result.Address, bluetooth.ConnectionParams{})
	if err != nil {
		return fmt.Errorf("connection error: %w", err)
	}

	s.linkMu.Lock()
	if ctx.Err() != nil {
		// The user disconnected while the link was coming back.
		s.linkMu.Unlock()
		device.Disconnect()
		return ctx.Err()
	}
	if cancel, ok := s.reconnectCancel[role]; ok {
		cancel()
		delete(s.reconnectCancel, role)
	}
	dataChan := s.dataChan
	handler := s.linkHandler
	// Stored under the same lock as the ctx check, so a concurrent Disconnect
	// either cancelled us above or will find and close this connection.
	s.setDeviceLocked(role, macAddress, device, dataChan != nil)
	s.linkMu.Unlock()

	s.watchLink(role, macAddress)
	if dataChan != nil {
		ptr := &device
		if role == domain.LinkDeviceTrainer {
			s.subscribeTrainer(ptr, dataChan)
			s.restoreTargets()
		} else {
			s.subscribeHR(ptr, dataChan)
		}
	}
	if handler != nil {
		handler(role, domain.LinkRestored)
	}
	return nil
}

func (s *RealService) UnsubscribeStats() {
	// No-op for real BLE: notification callbacks are registered at the OS
	// level via tinygo and persist across sessions. The same telemetry
	// channel is reused, so data flow continues uninterrupted when a new
	// game loop starts reading from it. Resetting the subscription flags
	// would cause a second DiscoverServices + EnableNotifications on the
	// next SubscribeStats, which breaks the BLE data flow on Linux/BlueZ.
}

func (s *RealService) SetGrade(grade float64) error {
	s.controlMutex.Lock()
	// If in ERG mode, ignore the route grid command.
	if s.currentMode == "ERG" {
		s.controlMutex.Unlock()
		return nil
	}
	s.targetGrade = grade
	isFEC := s.isFEC
	fecWriteChar := s.fecWriteChar
	trainerPointChar := s.trainerPointChar
	isReady := s.isReady
	s.controlMutex.Unlock()

	if isFEC && fecWriteChar != nil && isReady {
		msg := fec.EncodeTrackResistance(grade)
		go fecWriteChar.WriteWithoutResponse(msg)
	} else if !isFEC && trainerPointChar != nil {
		// Control for Pure FTMS Protocol (Sim Mode / Inclination)
		// Opcode: 0x03 (Set Target Inclination)
		// Resolution: 0.1%, Format: sint16 (Little Endian)
		val := int16(grade * 10.0)
		msg := []byte{0x03, byte(val & 0xFF), byte(val >> 8)}
		go trainerPointChar.WriteWithoutResponse(msg)
	}
	return nil
}

func (s *RealService) SetPower(watts float64) error {
	s.controlMutex.Lock()
	s.targetPower = watts
	isFEC := s.isFEC
	fecWriteChar := s.fecWriteChar
	trainerPointChar := s.trainerPointChar
	isReady := s.isReady
	s.controlMutex.Unlock()

	if isFEC && fecWriteChar != nil && isReady {
		fmt.Printf("[BLE] Setting ERG Power: %.1f W\n", watts)
		msg := fec.EncodeTargetPower(watts)
		go fecWriteChar.WriteWithoutResponse(msg)
	} else if !isFEC && trainerPointChar != nil {
		fmt.Printf("[BLE] Setting ERG Power (FTMS): %.1f W\n", watts)
		// Control for Pure FTMS Protocol (ERG Mode / Target Power)
		// Opcode: 0x05 (Set Target Power)
		// Resolution: 1W, Format: sint16 (Little Endian)
		val := int16(watts)
		msg := []byte{0x05, byte(val & 0xFF), byte(val >> 8)}
		go trainerPointChar.WriteWithoutResponse(msg)
	}
	return nil
}

func (s *RealService) SetTrainerMode(mode string) {
	s.controlMutex.Lock()
	defer s.controlMutex.Unlock()
	s.currentMode = mode
	fmt.Printf("[BLE] Trainer Mode Switched to: %s\n", mode)
}

// detach forgets one device and stops its reconnect, returning the live
// connection (if any) for the caller to close outside the lock.
func (s *RealService) detach(role domain.LinkDevice) (*bluetooth.Device, string) {
	s.linkMu.Lock()
	defer s.linkMu.Unlock()
	if cancel, ok := s.reconnectCancel[role]; ok {
		cancel()
		delete(s.reconnectCancel, role)
	}
	var device *bluetooth.Device
	var addr string
	if role == domain.LinkDeviceTrainer {
		device, addr = s.trainerDevice, s.trainerAddr
		s.trainerDevice, s.trainerAddr, s.trainerSubscribed = nil, "", false
	} else {
		device, addr = s.hrDevice, s.hrAddr
		s.hrDevice, s.hrAddr, s.hrSubscribed = nil, "", false
	}
	return device, addr
}

// closeLink stops watching addr before disconnecting, so the "disconnected"
// signal of an intentional disconnect does not trigger a reconnect.
func (s *RealService) closeLink(device *bluetooth.Device, addr string) {
	if addr != "" {
		s.links.unwatch(addr)
	}
	if device != nil {
		device.Disconnect()
	}
}

func (s *RealService) Disconnect() {
	trainer, trainerAddr := s.detach(domain.LinkDeviceTrainer)
	hr, hrAddr := s.detach(domain.LinkDeviceHR)
	s.resetControl()
	s.closeLink(trainer, trainerAddr)
	s.closeLink(hr, hrAddr)
	fmt.Println("[BLE] Devices Disconnected")
}

func (s *RealService) parseCyclingPower(buf []byte) (int16, uint8) {
	if len(buf) < 4 {
		return 0, 0
	}
	flags := uint16(buf[0]) | uint16(buf[1])<<8
	power := int16(uint16(buf[2]) | uint16(buf[3])<<8)
	offset := 4
	if flags&0x01 != 0 {
		offset += 1
	}
	if flags&0x04 != 0 {
		offset += 2
	}
	if flags&0x10 != 0 {
		offset += 6
	}
	if flags&0x20 != 0 && len(buf) >= offset+4 {
		revs := uint16(buf[offset]) | uint16(buf[offset+1])<<8
		timeVal := uint16(buf[offset+2]) | uint16(buf[offset+3])<<8
		return power, s.calcCadence(revs, timeVal)
	}
	return power, 0
}

func (s *RealService) calcCadence(revs, timeVal uint16) uint8 {
	if s.firstCrankRead {
		s.lastCrankRevs = revs
		s.lastCrankTime = timeVal
		s.firstCrankRead = false
		return 0
	}
	dRevs := revs - s.lastCrankRevs
	dTime := timeVal - s.lastCrankTime
	s.lastCrankRevs = revs
	s.lastCrankTime = timeVal
	if dTime == 0 {
		return 0
	}
	rpm := float64(dRevs) * 1024.0 * 60.0 / float64(dTime)
	if rpm > 200 || rpm < 0 {
		return 0
	}
	return uint8(rpm)
}

func parseHR(buf []byte) uint8 {
	if len(buf) < 2 {
		return 0
	}
	if buf[0]&0x01 == 0 {
		return buf[1]
	}
	return buf[1]
}

// DisconnectHR explicitly drops the Bluetooth connection with the HR monitor
func (s *RealService) DisconnectHR() {
	hr, addr := s.detach(domain.LinkDeviceHR)
	if hr == nil && addr == "" {
		return
	}
	s.closeLink(hr, addr)
	fmt.Println("[BLE] HR Device Disconnected")
}

// ScanForTrainers connects the antenna, searches for compatible reels for 5 seconds, and returns the list.
func (s *RealService) ScanForTrainers() ([]domain.BLEDevice, error) {
	if err := s.enableAdapter(); err != nil {
		return nil, fmt.Errorf("Bluetooth error: %w", err)
	}

	s.scanMu.Lock()
	defer s.scanMu.Unlock()

	var foundDevices []domain.BLEDevice
	// I a map to avoid adding the same device twice (the radio picks up the same signal multiple times).
	seen := make(map[string]bool)
	var mu sync.Mutex
	scanErrCh := make(chan error, 1)
	done := make(chan struct{})
	var callbackCount uint64

	fmt.Println("[BLE] Starting 5 second scan by Smart Trainers...")

	go func() {
		err := s.adapter.Scan(func(adapter *bluetooth.Adapter, result bluetooth.ScanResult) {
			callbackCount++
			if bleDebugEnabled() {
				fmt.Printf("[BLE][SCAN][%s][TRAINER] addr=%s name=%q rssi=%d hasCP=%v hasFTMS=%v hasFEC=%v hasFEC128=%v\n",
					runtime.GOOS,
					result.Address.String(),
					result.LocalName(),
					result.RSSI,
					result.HasServiceUUID(ServiceCyclingPower),
					result.HasServiceUUID(ServiceFitnessMach),
					result.HasServiceUUID(ServiceFEC),
					result.HasServiceUUID(ServiceFEC128),
				)
			}
			// Checks if it is a Trainer (FTMS or FE-C).
			// On Windows, the backend often does not expose advertised service UUIDs in ScanResult,
			// so we provide a fallback that lists named devices and validates services on connect.
			isTrainerAdv := result.HasServiceUUID(ServiceCyclingPower) ||
				result.HasServiceUUID(ServiceFitnessMach) ||
				result.HasServiceUUID(ServiceFEC) ||
				result.HasServiceUUID(ServiceFEC128)
			isWindowsFallback := runtime.GOOS == "windows" && result.LocalName() != ""

			if isTrainerAdv || isWindowsFallback {

				mac := result.Address.String()
				mu.Lock()
				if !seen[mac] {
					seen[mac] = true
					name := scanDisplayName(result)
					foundDevices = append(foundDevices, domain.BLEDevice{Name: name, Address: mac})
					fmt.Printf("[BLE] Found: %s (%s)\n", name, mac)
				}
				mu.Unlock()
			}
		})
		if err != nil {
			// Always print the underlying backend error (Windows WinRT errors, etc).
			fmt.Printf("[BLE] ScanForTrainers scan error: %v\n", err)
			select {
			case scanErrCh <- err:
			default:
			}
		}
		close(done)
	}()

	time.Sleep(5 * time.Second)
	s.adapter.StopScan()
	fmt.Printf("[BLE] StopScan requested (trainer scan). callbacks=%d\n", callbackCount)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		// Avoid blocking forever if the backend never returns.
		fmt.Println("[BLE] Warning: scan did not terminate 2s after StopScan")
	}

	select {
	case err := <-scanErrCh:
		return nil, fmt.Errorf("Bluetooth scan error: %w", err)
	default:
	}

	mu.Lock()
	defer mu.Unlock()
	fmt.Printf("[BLE] Trainer scan finished. found=%d callbacks=%d\n", len(foundDevices), callbackCount)
	return foundDevices, nil
}

// ScanForHR activates the antenna, searches for heart rate monitors for 5 seconds, and returns the list.
func (s *RealService) ScanForHR() ([]domain.BLEDevice, error) {
	if err := s.enableAdapter(); err != nil {
		return nil, fmt.Errorf("Bluetooth error: %w", err)
	}

	s.scanMu.Lock()
	defer s.scanMu.Unlock()

	var foundDevices []domain.BLEDevice
	seen := make(map[string]bool)
	var mu sync.Mutex
	scanErrCh := make(chan error, 1)
	done := make(chan struct{})
	var callbackCount uint64

	fmt.Println("[BLE] Starting 5 second scan by HR Monitors...")

	go func() {
		err := s.adapter.Scan(func(adapter *bluetooth.Adapter, result bluetooth.ScanResult) {
			callbackCount++
			if bleDebugEnabled() {
				fmt.Printf("[BLE][SCAN][%s][HR] addr=%s name=%q rssi=%d hasHR=%v\n",
					runtime.GOOS,
					result.Address.String(),
					result.LocalName(),
					result.RSSI,
					result.HasServiceUUID(ServiceHeartRate),
				)
			}
			// Similar Windows fallback: advertised HR service UUID may be unavailable in ScanResult.
			isHRAdv := result.HasServiceUUID(ServiceHeartRate)
			isWindowsFallback := runtime.GOOS == "windows" && result.LocalName() != ""

			if isHRAdv || isWindowsFallback {
				mac := result.Address.String()
				mu.Lock()
				if !seen[mac] {
					seen[mac] = true
					name := scanDisplayName(result)
					foundDevices = append(foundDevices, domain.BLEDevice{Name: name, Address: mac})
					fmt.Printf("[BLE] HR Found: %s (%s)\n", name, mac)
				}
				mu.Unlock()
			}
		})
		if err != nil {
			fmt.Printf("[BLE] ScanForHR scan error: %v\n", err)
			select {
			case scanErrCh <- err:
			default:
			}
		}
		close(done)
	}()

	time.Sleep(5 * time.Second)
	s.adapter.StopScan()
	fmt.Printf("[BLE] StopScan requested (hr scan). callbacks=%d\n", callbackCount)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		fmt.Println("[BLE] Warning: scan did not terminate 2s after StopScan")
	}

	select {
	case err := <-scanErrCh:
		return nil, fmt.Errorf("Bluetooth scan error: %w", err)
	default:
	}

	mu.Lock()
	defer mu.Unlock()
	fmt.Printf("[BLE] HR scan finished. found=%d callbacks=%d\n", len(foundDevices), callbackCount)
	return foundDevices, nil
}
