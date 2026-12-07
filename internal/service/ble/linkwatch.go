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
	"strings"
	"sync"
)

// linkWatcher calls the registered callback when the OS reports that a watched
// device dropped its connection. tinygo/bluetooth only reports remote
// disconnects in the peripheral role, so the central role needs its own watcher.
type linkWatcher struct {
	mu       sync.Mutex
	handlers map[string]func()
}

func newLinkWatcher() *linkWatcher {
	return &linkWatcher{handlers: make(map[string]func())}
}

// normalizeAddr makes addresses from scans and from the OS comparable.
func normalizeAddr(addr string) string {
	return strings.ToUpper(strings.ReplaceAll(addr, "_", ":"))
}

// watch registers onLost for addr, replacing any previous callback.
func (w *linkWatcher) watch(addr string, onLost func()) {
	w.mu.Lock()
	w.handlers[normalizeAddr(addr)] = onLost
	w.mu.Unlock()
}

// unwatch stops reporting addr. Call it before an intentional disconnect so the
// resulting "disconnected" signal is not treated as a dropped link.
func (w *linkWatcher) unwatch(addr string) {
	w.mu.Lock()
	delete(w.handlers, normalizeAddr(addr))
	w.mu.Unlock()
}

// reportLost fires and removes the callback for addr; it is a no-op when addr
// is not watched, so repeated signals for the same drop fire only once.
func (w *linkWatcher) reportLost(addr string) {
	w.mu.Lock()
	key := normalizeAddr(addr)
	onLost, ok := w.handlers[key]
	delete(w.handlers, key)
	w.mu.Unlock()
	if ok {
		go onLost()
	}
}

var (
	sharedWatcher     *linkWatcher
	sharedWatcherOnce sync.Once
)

// defaultLinkWatcher returns the process-wide watcher, starting the OS listener
// the first time. A single listener serves every RealService instance.
func defaultLinkWatcher() *linkWatcher {
	sharedWatcherOnce.Do(func() {
		sharedWatcher = newLinkWatcher()
		startOSLinkListener(sharedWatcher)
	})
	return sharedWatcher
}
