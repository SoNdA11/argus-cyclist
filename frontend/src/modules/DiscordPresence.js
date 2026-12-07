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

// Settings toggle for the Discord Rich Presence. The backend owns the
// connection; this module only persists the opt-in and renders its status.

const STORAGE_KEY = 'argus.discordPresence';

const STATUS_VIEW = {
    off: { text: 'Off', color: '' },
    waiting: { text: 'Waiting for Discord', color: '#f59e0b' },
    connected: { text: 'Active', color: 'var(--argus-safe)' },
};

function readOptIn() {
    try { return localStorage.getItem(STORAGE_KEY) === '1'; } catch { return false; }
}

function writeOptIn(on) {
    try { localStorage.setItem(STORAGE_KEY, on ? '1' : '0'); } catch { /* storage unavailable */ }
}

export function initDiscordPresence() {
    const api = window.go?.main?.App;
    const status = document.getElementById('statusDiscord');
    const button = document.getElementById('btnToggleDiscord');
    if (!api?.SetDiscordPresence || !status || !button) {
        // Mobile / browser preview: Rich Presence needs the desktop backend.
        document.getElementById('discordRow')?.classList.add('hidden');
        return;
    }

    let enabled = readOptIn();

    const render = (state) => {
        const view = STATUS_VIEW[state] || STATUS_VIEW.off;
        status.innerText = view.text;
        status.style.color = view.color;
        button.innerText = enabled ? 'Disable' : 'Enable';
        button.setAttribute('aria-pressed', enabled ? 'true' : 'false');
    };

    const apply = async () => {
        try {
            render(await api.SetDiscordPresence(enabled));
        } catch (err) {
            console.error('Discord Rich Presence:', err);
            render('off');
        }
    };

    window.runtime?.EventsOn?.('discord_presence_status', render);
    button.addEventListener('click', () => {
        enabled = !enabled;
        writeOptIn(enabled);
        apply();
    });

    if (enabled) apply();
    else render('off');
}
