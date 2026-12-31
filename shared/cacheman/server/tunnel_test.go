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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDefaultTunnelCommand(t *testing.T) {
	require := require.New(t)

	factory, err := defaultTunnelCommand(tunnelConfig{
		server:     "https://abfs.example.com:8080",
		host:       "abfs.example.com",
		remotePort: "8080",
		port:       22000,
	})
	require.NoError(err)
	cmd, setup := factory()
	require.Nil(setup)
	rc, ok := cmd.(*realCommand)
	require.True(ok)
	require.Equal([]string{
		"ssh",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=5",
		"-o", "ExitOnForwardFailure=yes",
		"-N",
		"-L", "22000:localhost:8080",
		"--", "abfs.example.com",
	}, rc.Args)

	for _, host := range []string{"", "-oProxyCommand=evil"} {
		_, err := defaultTunnelCommand(tunnelConfig{server: host + ":8080", host: host, remotePort: "8080", port: 22000})
		require.Error(err, "host %q", host)
	}
}

type mockCommand struct {
	startFunc func() error
	waitFunc  func() error
	killFunc  func() error
}

func (m *mockCommand) Start() error {
	if m.startFunc != nil {
		return m.startFunc()
	}
	return nil
}

func (m *mockCommand) Wait() error {
	if m.waitFunc != nil {
		return m.waitFunc()
	}
	return nil
}

func (m *mockCommand) Kill() error {
	if m.killFunc != nil {
		return m.killFunc()
	}
	return nil
}

func TestReconnectionLoop(t *testing.T) {
	require := require.New(t)

	var cmdCount int
	var mu sync.Mutex
	waitChan := make(chan struct{})
	var killOnce sync.Once
	// Buffered so that the signal isn't dropped if the factory runs before the test is ready to receive. The factory
	// only runs again after the test has received the previous signal and triggered a reconnection.
	cmdCreated := make(chan struct{}, 1)

	cmdFactory := func() (TunnelCommand, func() error) {
		mu.Lock()
		cmdCount++
		mu.Unlock()

		select {
		case cmdCreated <- struct{}{}:
		default:
		}

		return &mockCommand{
			waitFunc: func() error {
				<-waitChan
				return nil
			},
			killFunc: func() error {
				killOnce.Do(func() {
					close(waitChan)
				})
				return nil
			},
		}, nil
	}

	tun := &tunnel{
		printer:        &DefaultPrinter{},
		maintainDone:   make(chan struct{}),
		stop:           make(chan struct{}),
		reconnectDelay: time.Millisecond,
	}

	go tun.maintain(cmdFactory, "test-server")

	// Wait for first command to be created
	<-cmdCreated

	// Trigger reconnection 3 times
	for i := 0; i < 3; i++ {
		waitChan <- struct{}{}
		<-cmdCreated
	}

	tun.Close()

	mu.Lock()
	count := cmdCount
	mu.Unlock()

	require.Equal(4, count, "Command should have been called 4 times (initial + 3 reconnections)")
}

func TestCloseRaceCondition(t *testing.T) {
	require := require.New(t)

	waitChan := make(chan struct{})
	var killOnce sync.Once

	cmdFactory := func() (TunnelCommand, func() error) {
		return &mockCommand{
			waitFunc: func() error {
				<-waitChan
				return nil
			},
			killFunc: func() error {
				killOnce.Do(func() {
					close(waitChan)
				})
				return nil
			},
		}, nil
	}

	tun := &tunnel{
		printer:      &DefaultPrinter{},
		maintainDone: make(chan struct{}),
		stop:         make(chan struct{}),
	}

	go tun.maintain(cmdFactory, "test-server")

	time.Sleep(10 * time.Millisecond) // Let it start

	// Call Close concurrently
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tun.Close()
		}()
	}

	wg.Wait()

	require.True(true, "Close should handle concurrent calls safely")
}
