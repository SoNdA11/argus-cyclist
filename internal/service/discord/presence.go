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

package discord

import (
	"fmt"
	"io"
	"reflect"
	"sync"
	"time"
)

// Status is the state of the Rich Presence integration shown in the settings.
type Status string

const (
	StatusOff       Status = "off"       // Disabled by the user
	StatusWaiting   Status = "waiting"   // Enabled, Discord desktop not reachable yet
	StatusConnected Status = "connected" // Activity is being shown
)

// Button is a link shown under the activity (up to two). Discord hides them
// on the user's own profile; other people see them.
type Button struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// Activity is what the profile shows. Image fields are asset keys uploaded in
// the Developer Portal (Rich Presence > Art Assets) or https URLs.
type Activity struct {
	Details    string    // First line, e.g. "Riding · Litoral Potiguar"
	State      string    // Second line, e.g. "215 W · 32 km/h · 12.4 km"
	Start      time.Time // Shows "00:24:18 elapsed" when set
	LargeImage string
	LargeText  string
	SmallImage string
	SmallText  string
	Buttons    []Button
}

type wireTimestamps struct {
	Start int64 `json:"start,omitempty"`
}

type wireAssets struct {
	LargeImage string `json:"large_image,omitempty"`
	LargeText  string `json:"large_text,omitempty"`
	SmallImage string `json:"small_image,omitempty"`
	SmallText  string `json:"small_text,omitempty"`
}

type wireActivity struct {
	Details    string          `json:"details,omitempty"`
	State      string          `json:"state,omitempty"`
	Timestamps *wireTimestamps `json:"timestamps,omitempty"`
	Assets     *wireAssets     `json:"assets,omitempty"`
	Buttons    []Button        `json:"buttons,omitempty"`
}

// Discord rejects fields longer than 128 characters and buttons over 32.
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func (a *Activity) wire() *wireActivity {
	if a == nil {
		return nil
	}
	w := &wireActivity{Details: clip(a.Details, 128), State: clip(a.State, 128)}
	if !a.Start.IsZero() {
		w.Timestamps = &wireTimestamps{Start: a.Start.Unix()}
	}
	if a.LargeImage != "" || a.SmallImage != "" {
		w.Assets = &wireAssets{
			LargeImage: a.LargeImage, LargeText: clip(a.LargeText, 128),
			SmallImage: a.SmallImage, SmallText: clip(a.SmallText, 128),
		}
	}
	for i, b := range a.Buttons {
		if i == 2 {
			break
		}
		w.Buttons = append(w.Buttons, Button{Label: clip(b.Label, 32), URL: b.URL})
	}
	return w
}

// majorChange reports a change worth showing right away (a new activity, a
// pause or a resume); anything else is a live number that can wait.
func majorChange(prev, next *wireActivity) bool {
	if (prev == nil) != (next == nil) {
		return true
	}
	if prev == nil {
		return false
	}
	return prev.Details != next.Details ||
		(prev.Timestamps == nil) != (next.Timestamps == nil) ||
		!reflect.DeepEqual(prev.Assets, next.Assets)
}

// Presence keeps the Discord activity in sync with the latest desired one.
// Callers may push activities as often as they like: updates are coalesced
// and rate limited to respect Discord's limit (5 updates per 20 s).
type Presence struct {
	clientID string
	dial     func() (io.ReadWriteCloser, error)

	// Pacing, overridable in tests.
	tick           time.Duration // How often the loop re-evaluates
	retryInterval  time.Duration // Wait between attempts to reach Discord
	majorInterval  time.Duration // Minimum gap before showing a major change
	minorInterval  time.Duration // Minimum gap before refreshing live numbers
	requestTimeout time.Duration // Deadline for one IPC round trip

	mu       sync.Mutex
	enabled  bool
	desired  *wireActivity
	status   Status
	onStatus func(Status)
	started  bool
	stop     chan struct{}
	done     chan struct{}
}

// New creates a disabled Presence for the Developer Portal application id.
func New(clientID string) *Presence {
	return &Presence{
		clientID:       clientID,
		dial:           dialDiscord,
		tick:           time.Second,
		retryInterval:  15 * time.Second,
		majorInterval:  5 * time.Second,
		minorInterval:  15 * time.Second,
		requestTimeout: 5 * time.Second,
		status:         StatusOff,
		stop:           make(chan struct{}),
		done:           make(chan struct{}),
	}
}

// OnStatus registers a callback for status changes (called from the loop).
func (p *Presence) OnStatus(fn func(Status)) {
	p.mu.Lock()
	p.onStatus = fn
	p.mu.Unlock()
}

// Status returns the current integration status.
func (p *Presence) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status
}

// Enabled reports whether the user turned the integration on.
func (p *Presence) Enabled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.enabled
}

// SetEnabled turns the integration on or off. Turning it off clears the
// activity from the profile and closes the connection.
func (p *Presence) SetEnabled(on bool) {
	p.mu.Lock()
	p.enabled = on
	if on && !p.started {
		p.started = true
		go p.loop()
	}
	p.mu.Unlock()
	// Report "waiting" right away; the loop moves to connected once Discord answers.
	if on && p.Status() == StatusOff {
		p.setStatus(StatusWaiting)
	}
}

// SetActivity sets the activity to show; nil clears it.
func (p *Presence) SetActivity(a *Activity) {
	w := a.wire()
	p.mu.Lock()
	p.desired = w
	p.mu.Unlock()
}

// Close clears the activity and stops the loop.
func (p *Presence) Close() {
	p.mu.Lock()
	started := p.started
	p.mu.Unlock()
	if !started {
		return
	}
	select {
	case <-p.stop:
	default:
		close(p.stop)
	}
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
	}
}

func (p *Presence) setStatus(s Status) {
	p.mu.Lock()
	changed := p.status != s
	p.status = s
	fn := p.onStatus
	p.mu.Unlock()
	if changed && fn != nil {
		fn(s)
	}
}

type deadliner interface{ SetDeadline(time.Time) error }

func (p *Presence) withDeadline(c *conn, fn func() error) error {
	if d, ok := c.rw.(deadliner); ok {
		_ = d.SetDeadline(time.Now().Add(p.requestTimeout))
	}
	return fn()
}

func (p *Presence) connect() (*conn, error) {
	rw, err := p.dial()
	if err != nil {
		return nil, err
	}
	if d, ok := rw.(deadliner); ok {
		_ = d.SetDeadline(time.Now().Add(p.requestTimeout))
	}
	c, err := handshake(rw, p.clientID)
	if err != nil {
		rw.Close()
		return nil, err
	}
	return c, nil
}

func (p *Presence) loop() {
	defer close(p.done)
	ticker := time.NewTicker(p.tick)
	defer ticker.Stop()

	var (
		c         *conn
		sent      *wireActivity
		hasSent   bool // sent is meaningful (nil means "cleared")
		lastSend  time.Time
		lastDial  time.Time
		dialError string
	)
	drop := func() {
		if c != nil {
			c.close()
			c = nil
		}
		hasSent = false
	}
	defer func() {
		if c != nil {
			_ = p.withDeadline(c, func() error { return c.setActivity(nil) })
			drop()
		}
		p.setStatus(StatusOff)
	}()

	for {
		select {
		case <-p.stop:
			return
		case <-ticker.C:
		}

		p.mu.Lock()
		enabled, desired := p.enabled, p.desired
		p.mu.Unlock()

		if !enabled {
			if c != nil {
				_ = p.withDeadline(c, func() error { return c.setActivity(nil) })
				drop()
			}
			p.setStatus(StatusOff)
			continue
		}

		if c == nil {
			if !lastDial.IsZero() && time.Since(lastDial) < p.retryInterval {
				continue
			}
			lastDial = time.Now()
			conn, err := p.connect()
			if err != nil {
				if msg := err.Error(); msg != dialError {
					dialError = msg
					fmt.Println("[Discord] Rich Presence unavailable:", err)
				}
				p.setStatus(StatusWaiting)
				continue
			}
			dialError = ""
			c = conn
			fmt.Println("[Discord] Connected to the Discord client.")
			p.setStatus(StatusConnected)
		}

		if hasSent && reflect.DeepEqual(sent, desired) {
			continue
		}
		gap := p.minorInterval
		if !hasSent || majorChange(sent, desired) {
			gap = p.majorInterval
		}
		if !lastSend.IsZero() && time.Since(lastSend) < gap {
			continue
		}

		err := p.withDeadline(c, func() error { return c.setActivity(desired) })
		lastSend = time.Now()
		if err != nil {
			fmt.Println("[Discord] Activity update failed:", err)
			drop()
			lastDial = time.Now()
			p.setStatus(StatusWaiting)
			continue
		}
		sent, hasSent = desired, true
	}
}
