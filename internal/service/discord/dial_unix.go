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

//go:build !windows

package discord

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"
)

// sandboxDirs are where sandboxed Discord builds expose their socket, relative
// to the runtime dir: Flatpak (stable/canary), Snap and the Vesktop Flatpak.
var sandboxDirs = []string{
	"",
	"app/com.discordapp.Discord",
	"app/com.discordapp.DiscordCanary",
	"snap.discord",
	"snap.discord-canary",
	".flatpak/dev.vencord.Vesktop/xdg-run",
}

// socketCandidates lists every path where a Discord IPC socket may live.
func socketCandidates() []string {
	var bases []string
	for _, env := range []string{"XDG_RUNTIME_DIR", "TMPDIR", "TMP", "TEMP"} {
		if v := os.Getenv(env); v != "" {
			bases = append(bases, v)
		}
	}
	bases = append(bases, "/tmp")

	var paths []string
	for _, base := range bases {
		for _, dir := range sandboxDirs {
			for i := range 10 {
				paths = append(paths, filepath.Join(base, dir, fmt.Sprintf("discord-ipc-%d", i)))
			}
		}
	}
	return paths
}

// dialDiscord connects to the first Discord IPC socket that accepts.
func dialDiscord() (io.ReadWriteCloser, error) {
	for _, path := range socketCandidates() {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		c, err := net.DialTimeout("unix", path, 2*time.Second)
		if err == nil {
			return c, nil
		}
	}
	return nil, errNoDiscord
}
