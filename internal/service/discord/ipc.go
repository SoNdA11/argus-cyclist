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

// Package discord shows the rider's activity on their Discord profile (Rich
// Presence). It talks to the Discord desktop client through its local IPC
// socket: no network access, no bot and no OAuth are involved.
package discord

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync/atomic"
)

// IPC opcodes of the Discord RPC protocol.
const (
	opHandshake uint32 = 0
	opFrame     uint32 = 1
	opClose     uint32 = 2
	opPing      uint32 = 3
	opPong      uint32 = 4
)

// maxFrameSize guards against a corrupt length prefix.
const maxFrameSize = 64 * 1024

var errNoDiscord = errors.New("discord client not running")

// conn is one IPC session with the Discord client.
type conn struct {
	rw    io.ReadWriteCloser
	nonce atomic.Uint64
}

func writeFrame(w io.Writer, op uint32, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	buf := make([]byte, 8+len(body))
	binary.LittleEndian.PutUint32(buf[0:4], op)
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(body)))
	copy(buf[8:], body)
	_, err = w.Write(buf)
	return err
}

func readFrame(r io.Reader) (uint32, []byte, error) {
	var header [8]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}
	op := binary.LittleEndian.Uint32(header[0:4])
	size := binary.LittleEndian.Uint32(header[4:8])
	if size > maxFrameSize {
		return 0, nil, fmt.Errorf("discord ipc: frame too large (%d bytes)", size)
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		return 0, nil, err
	}
	return op, body, nil
}

// reply is the subset of a Discord RPC response the client needs.
type reply struct {
	Cmd  string `json:"cmd"`
	Evt  string `json:"evt"`
	Data struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"data"`
	// Close frames carry the reason at the top level.
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// handshake opens the session; Discord answers with a READY dispatch, or with
// a close frame when the client id is unknown.
func handshake(rw io.ReadWriteCloser, clientID string) (*conn, error) {
	if err := writeFrame(rw, opHandshake, map[string]any{"v": 1, "client_id": clientID}); err != nil {
		return nil, err
	}
	c := &conn{rw: rw}
	r, err := c.await()
	if err != nil {
		return nil, err
	}
	if r.Evt != "READY" {
		return nil, fmt.Errorf("discord ipc: unexpected handshake reply %q", r.Evt)
	}
	return c, nil
}

// await reads frames until a command reply arrives, answering pings.
func (c *conn) await() (reply, error) {
	for {
		op, body, err := readFrame(c.rw)
		if err != nil {
			return reply{}, err
		}
		switch op {
		case opPing:
			if err := writeRaw(c.rw, opPong, body); err != nil {
				return reply{}, err
			}
			continue
		case opClose:
			var r reply
			_ = json.Unmarshal(body, &r)
			return reply{}, fmt.Errorf("discord ipc: closed by client (%d %s)", r.Code, r.Message)
		case opFrame:
			var r reply
			if err := json.Unmarshal(body, &r); err != nil {
				return reply{}, fmt.Errorf("discord ipc: bad reply: %w", err)
			}
			if r.Evt == "ERROR" {
				return r, fmt.Errorf("discord ipc: %s (%d)", r.Data.Message, r.Data.Code)
			}
			return r, nil
		}
	}
}

func writeRaw(w io.Writer, op uint32, body []byte) error {
	buf := make([]byte, 8+len(body))
	binary.LittleEndian.PutUint32(buf[0:4], op)
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(body)))
	copy(buf[8:], body)
	_, err := w.Write(buf)
	return err
}

// setActivity replaces the activity shown on the profile; nil clears it.
func (c *conn) setActivity(a *wireActivity) error {
	args := map[string]any{"pid": os.Getpid()}
	if a != nil {
		args["activity"] = a
	}
	payload := map[string]any{
		"cmd":   "SET_ACTIVITY",
		"args":  args,
		"nonce": strconv.FormatUint(c.nonce.Add(1), 10),
	}
	if err := writeFrame(c.rw, opFrame, payload); err != nil {
		return err
	}
	_, err := c.await()
	return err
}

func (c *conn) close() error {
	_ = writeFrame(c.rw, opClose, map[string]any{})
	return c.rw.Close()
}
