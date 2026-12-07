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
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDiscord plays the Discord client side of the IPC protocol.
type fakeDiscord struct {
	t         *testing.T
	clientID  string
	mu        sync.Mutex
	handshake map[string]any
	updates   []map[string]any // "activity" argument of each SET_ACTIVITY (nil = clear)
}

func (f *fakeDiscord) dial() (io.ReadWriteCloser, error) {
	client, server := net.Pipe()
	go f.serve(server)
	return client, nil
}

func (f *fakeDiscord) serve(c net.Conn) {
	defer c.Close()
	op, body, err := readFrame(c)
	if err != nil || op != opHandshake {
		return
	}
	var hs map[string]any
	_ = json.Unmarshal(body, &hs)
	f.mu.Lock()
	f.handshake = hs
	f.mu.Unlock()
	if hs["client_id"] != f.clientID {
		writeFrame(c, opClose, map[string]any{"code": 4000, "message": "Invalid Client ID"})
		return
	}
	writeFrame(c, opFrame, map[string]any{"cmd": "DISPATCH", "evt": "READY"})

	for {
		op, body, err := readFrame(c)
		if err != nil || op == opClose {
			return
		}
		var msg struct {
			Cmd   string         `json:"cmd"`
			Args  map[string]any `json:"args"`
			Nonce string         `json:"nonce"`
		}
		_ = json.Unmarshal(body, &msg)
		if msg.Cmd != "SET_ACTIVITY" || msg.Nonce == "" {
			f.t.Errorf("unexpected command %q (nonce %q)", msg.Cmd, msg.Nonce)
		}
		activity, _ := msg.Args["activity"].(map[string]any)
		f.mu.Lock()
		f.updates = append(f.updates, activity)
		f.mu.Unlock()
		writeFrame(c, opFrame, map[string]any{"cmd": "SET_ACTIVITY", "nonce": msg.Nonce})
	}
}

func (f *fakeDiscord) snapshot() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.updates...)
}

func fastPresence(clientID string, dial func() (io.ReadWriteCloser, error)) *Presence {
	p := New(clientID)
	p.dial = dial
	p.tick = 5 * time.Millisecond
	p.retryInterval = 20 * time.Millisecond
	p.majorInterval = 20 * time.Millisecond
	p.minorInterval = 200 * time.Millisecond
	p.requestTimeout = time.Second
	return p
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestFrameRoundTrip(t *testing.T) {
	var buf strings.Builder
	if err := writeFrame(&buf, opFrame, map[string]string{"cmd": "X"}); err != nil {
		t.Fatal(err)
	}
	op, body, err := readFrame(strings.NewReader(buf.String()))
	if err != nil || op != opFrame || string(body) != `{"cmd":"X"}` {
		t.Fatalf("got op=%d body=%s err=%v", op, body, err)
	}
}

func TestPresenceShowsAndClearsActivity(t *testing.T) {
	fake := &fakeDiscord{t: t, clientID: "123"}
	p := fastPresence("123", fake.dial)
	defer p.Close()

	p.SetActivity(&Activity{
		Details: "Riding · Litoral", State: "200 W", Start: time.Unix(1700000000, 0),
		LargeImage: "logo", Buttons: []Button{{Label: "GitHub", URL: "https://example.com"}},
	})
	p.SetEnabled(true)

	waitFor(t, "first activity", func() bool { return len(fake.snapshot()) == 1 })
	if p.Status() != StatusConnected {
		t.Fatalf("status = %s, want connected", p.Status())
	}
	got := fake.snapshot()[0]
	if got["details"] != "Riding · Litoral" || got["state"] != "200 W" {
		t.Fatalf("unexpected activity: %v", got)
	}
	if ts, _ := got["timestamps"].(map[string]any); ts["start"] != float64(1700000000) {
		t.Fatalf("missing start timestamp: %v", got)
	}

	p.SetEnabled(false)
	waitFor(t, "clear on disable", func() bool {
		u := fake.snapshot()
		return len(u) == 2 && u[1] == nil
	})
	waitFor(t, "status off", func() bool { return p.Status() == StatusOff })
}

func TestPresenceThrottlesLiveNumbers(t *testing.T) {
	fake := &fakeDiscord{t: t, clientID: "123"}
	p := fastPresence("123", fake.dial)
	defer p.Close()

	p.SetActivity(&Activity{Details: "Riding", State: "100 W"})
	p.SetEnabled(true)
	waitFor(t, "first activity", func() bool { return len(fake.snapshot()) == 1 })

	// Live numbers change every few ms; only the latest one is sent once the
	// minor interval passes.
	for w := 101; w <= 120; w++ {
		p.SetActivity(&Activity{Details: "Riding", State: strings.Repeat("x", w-100)})
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(60 * time.Millisecond)
	if n := len(fake.snapshot()); n != 1 {
		t.Fatalf("live numbers sent before the minor interval: %d updates", n)
	}
	waitFor(t, "coalesced update", func() bool { return len(fake.snapshot()) == 2 })
	if got := fake.snapshot()[1]["state"]; got != strings.Repeat("x", 20) {
		t.Fatalf("sent %v, want the latest state", got)
	}

	// A new activity (major change) goes out after the short interval.
	p.SetActivity(&Activity{Details: "Paused"})
	waitFor(t, "major change", func() bool { return len(fake.snapshot()) == 3 })
}

func TestPresenceWaitsForDiscord(t *testing.T) {
	var mu sync.Mutex
	available := false
	fake := &fakeDiscord{t: t, clientID: "123"}
	dial := func() (io.ReadWriteCloser, error) {
		mu.Lock()
		defer mu.Unlock()
		if !available {
			return nil, errNoDiscord
		}
		return fake.dial()
	}
	p := fastPresence("123", dial)
	defer p.Close()

	p.SetActivity(&Activity{Details: "Riding"})
	p.SetEnabled(true)
	waitFor(t, "waiting status", func() bool { return p.Status() == StatusWaiting })

	mu.Lock()
	available = true
	mu.Unlock()
	waitFor(t, "activity after Discord starts", func() bool { return len(fake.snapshot()) == 1 })
}

func TestHandshakeRejectsUnknownClient(t *testing.T) {
	fake := &fakeDiscord{t: t, clientID: "123"}
	rw, _ := fake.dial()
	_, err := handshake(rw, "999")
	if err == nil || !strings.Contains(err.Error(), "Invalid Client ID") {
		t.Fatalf("err = %v, want invalid client id", err)
	}
}

func TestWireClipsLongFields(t *testing.T) {
	a := &Activity{Details: strings.Repeat("a", 200), Buttons: []Button{
		{Label: strings.Repeat("b", 40), URL: "u"}, {Label: "2", URL: "u"}, {Label: "3", URL: "u"},
	}}
	w := a.wire()
	if n := len([]rune(w.Details)); n != 128 {
		t.Fatalf("details has %d runes, want 128", n)
	}
	if len(w.Buttons) != 2 || len([]rune(w.Buttons[0].Label)) != 32 {
		t.Fatalf("buttons not clipped: %+v", w.Buttons)
	}
	if (&Activity{}).wire().Timestamps != nil {
		t.Fatal("zero start must not send a timestamp")
	}
	var nilActivity *Activity
	if nilActivity.wire() != nil {
		t.Fatal("nil activity must clear")
	}
}

func TestDialErrorIsReported(t *testing.T) {
	p := fastPresence("123", func() (io.ReadWriteCloser, error) { return nil, errors.New("boom") })
	defer p.Close()
	var mu sync.Mutex
	var statuses []Status
	p.OnStatus(func(s Status) { mu.Lock(); statuses = append(statuses, s); mu.Unlock() })
	p.SetEnabled(true)
	waitFor(t, "waiting callback", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(statuses) > 0 && statuses[0] == StatusWaiting
	})
}
