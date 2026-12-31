// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	// connectionTimeout is only respected when first setting up the connection, not on reconnects
	connectionTimeout = 5 * time.Second
	// logFrequency limits the logging in case ssh repeatedly fails to connect
	logFrequency = 1 * time.Minute
)

// TunnelCommand abstracts the execution of external commands for testing.
type TunnelCommand interface {
	Start() error
	Wait() error
	Kill() error
}

// realCommand wraps exec.Cmd to implement TunnelCommand.
type realCommand struct {
	*exec.Cmd
}

func (c *realCommand) Kill() error {
	if c.Process != nil {
		return c.Process.Kill()
	}
	return nil
}

// tunnelConfig describes one tunnel that forwards localhost:port to server.
type tunnelConfig struct {
	server     string // the configured remote server, "<host>:<port>" or "https://<host>:<port>"
	host       string // host part of server
	remotePort string // port part of server
	project    string // remote-project config
	zone       string // remote-zone config
	port       int    // local port
	// logf logs with rate limiting.
	logf func(format string, v ...any)
}

// newTunnelCommand returns the factory that creates the tunnel command for cfg.
// The factory is called on every (re)connect. It may also return a setup
// function, which is run once before the first reconnect.
var newTunnelCommand = defaultTunnelCommand

// defaultTunnelCommand forwards the port with plain ssh to the server's host.
// User, identity and proxy settings come from ~/.ssh/config, and authentication
// must work without prompting.
func defaultTunnelCommand(cfg tunnelConfig) (func() (TunnelCommand, func() error), error) {
	if cfg.host == "" || strings.HasPrefix(cfg.host, "-") {
		return nil, fmt.Errorf("invalid tunnel host %q in server %q", cfg.host, cfg.server)
	}
	return func() (TunnelCommand, func() error) {
		cmd := exec.Command(
			"ssh",
			"-o", "BatchMode=yes",
			"-o", "ConnectTimeout=5",
			"-o", "ExitOnForwardFailure=yes",
			"-N",
			"-L", fmt.Sprintf("%d:localhost:%s", cfg.port, cfg.remotePort),
			"--", cfg.host)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return &realCommand{cmd}, nil
	}, nil
}

type tunnel struct {
	printer        Printer
	cmdLock        sync.Mutex
	cmd            TunnelCommand
	maintainDone   chan struct{}
	stop           chan struct{}
	lastLog        time.Time
	reconnectDelay time.Duration
}

func PortForward(p Printer, zone, project, server string, port int) (*tunnel, error) {
	return portForward(nil, p, zone, project, server, port)
}

func portForward(stop <-chan struct{}, p Printer, zone, project, server string, port int) (*tunnel, error) {
	t := &tunnel{
		printer:      p,
		maintainDone: make(chan struct{}),
		stop:         make(chan struct{}),
	}

	hostPort := server
	if strings.HasPrefix(server, "https://") {
		hostPort = strings.TrimPrefix(server, "https://")
	}
	serverName, remotePort, err := net.SplitHostPort(hostPort)
	if err != nil {
		return nil, fmt.Errorf("expected <host>:<port> as server %q: %w", server, err)
	}

	cmdFactory, err := newTunnelCommand(tunnelConfig{
		server:     server,
		host:       serverName,
		remotePort: remotePort,
		project:    project,
		zone:       zone,
		port:       port,
		logf:       t.logRateLimitf,
	})
	if err != nil {
		return nil, err
	}

	go t.maintain(cmdFactory, server)

	start := time.Now()

	for time.Since(start) < connectionTimeout {
		conn, err := net.Dial("tcp", fmt.Sprintf("localhost:%d", port))
		if err != nil {
			select {
			case <-stop:
				t.Close()
				return nil, context.Canceled
			case <-time.After(time.Second):
			}
			continue
		}
		if err := conn.Close(); err != nil {
			t.Close()
			return nil, fmt.Errorf("failed to close tunnel test connection: %w", err)
		}
		return t, nil
	}

	t.logRateLimitf("tunnel: initial connection to %q on port %d timed out after %s, continuing in background...\n", server, port, connectionTimeout)
	return t, nil
}

func (t *tunnel) Close() {
	t.cmdLock.Lock()
	select {
	case <-t.stop:
		// Already closing
		t.cmdLock.Unlock()
	default:
		close(t.stop)
		if t.cmd != nil {
			if err := t.cmd.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.printer.Printf("Failed to kill tunnel command: %v\n", err)
			}
		}
		t.cmdLock.Unlock()
	}
	t.printer.Printf("waiting on tunnel command to exit...\n")
	<-t.maintainDone
}

// maintain keeps a command running
func (t *tunnel) maintain(cmdFactory func() (TunnelCommand, func() error), server string) {
	defer close(t.maintainDone)
	var setupFunc func() error
	// integer could overflow after 68 years (this is humor)
	for i := 0; ; i++ {
		if i == 1 && setupFunc != nil {
			if err := setupFunc(); err != nil {
				t.printer.Printf("tunnel: setup had an error with the "+
					"credential setup so all future connections might fail: %v\n", err)
			}
		}
		t.cmdLock.Lock()
		select {
		case <-t.stop:
			t.cmdLock.Unlock()
			return
		default:
		}
		t.cmd, setupFunc = cmdFactory()
		err := t.cmd.Start()
		t.cmdLock.Unlock()

		if err == nil {
			err = t.cmd.Wait()
		}

		select {
		case <-t.stop:
			return
		default:
		}

		t.logRateLimitf("tunnel to server %q closed, will try to reconnect. err: %v\n", server, err)
		delay := t.reconnectDelay
		if delay == 0 {
			delay = time.Second
		}
		select {
		case <-time.After(delay):
		case <-t.stop:
			return
		}
	}
}

func (t *tunnel) logRateLimitf(format string, v ...any) {
	if time.Since(t.lastLog) > logFrequency {
		t.printer.Printf(format, v...)
		t.lastLog = time.Now()
	}
}
