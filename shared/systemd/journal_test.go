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

package systemd

import (
	"bytes"
	"context"
	"os/exec"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/shared/cmd/root"
)

type mockServicer struct {
	name        string
	serviceName string
}

func (m *mockServicer) Name() string {
	return m.name
}

func (m *mockServicer) Service() Service {
	return Service{
		Name: m.serviceName,
	}
}

func mockExecCommandContext(t *testing.T) *[][]string {
	t.Helper()
	var captured [][]string
	oldExecCommandContext := execCommandContext

	execCommandContext = func(ctx context.Context, name string, arg ...string) *exec.Cmd {
		captured = append(captured, append([]string{name}, arg...))
		return exec.Command("true")
	}

	t.Cleanup(func() {
		execCommandContext = oldExecCommandContext
	})

	return &captured
}

func TestJournalCmd_Spec(t *testing.T) {
	srv := &mockServicer{name: "Cacheman", serviceName: "cacheman@default"}
	cmd := NewJournalCmd(root.NewRootCommand(), srv)
	spec := cmd.Spec()

	assert.Equal(t, "journal", spec.Name)
	assert.Contains(t, spec.Aliases, "journalctl")
	assert.True(t, spec.RawArgs)
	assert.Equal(t, []any{srv}, spec.ProviderInjects)
}

func TestJournalCmd_DefaultInstance(t *testing.T) {
	captured := mockExecCommandContext(t)

	srv := &mockServicer{name: "Cacheman", serviceName: "cacheman@default"}
	cmd := NewJournalCmd(root.NewRootCommand(), srv)

	fl := pflag.NewFlagSet("journal", pflag.ContinueOnError)
	err := cmd.Exec(context.Background(), fl)
	require.NoError(t, err)

	require.Len(t, *captured, 1)
	assert.Equal(t, []string{
		"journalctl",
		"--user",
		"-u",
		"cacheman@default.service",
	}, (*captured)[0])
}

func TestJournalCmd_CustomInstance(t *testing.T) {
	captured := mockExecCommandContext(t)

	srv := &mockServicer{name: "Cacheman", serviceName: "cacheman@my-custom-inst"}
	cmd := NewJournalCmd(root.NewRootCommand(), srv)

	fl := pflag.NewFlagSet("journal", pflag.ContinueOnError)
	err := cmd.Exec(context.Background(), fl)
	require.NoError(t, err)

	require.Len(t, *captured, 1)
	assert.Equal(t, []string{
		"journalctl",
		"--user",
		"-u",
		"cacheman@my-custom-inst.service",
	}, (*captured)[0])
}

func TestJournalCmd_WithArguments(t *testing.T) {
	captured := mockExecCommandContext(t)

	srv := &mockServicer{name: "Cacheman", serviceName: "cacheman@default"}
	cmd := NewJournalCmd(root.NewRootCommand(), srv)

	fl := pflag.NewFlagSet("journal", pflag.ContinueOnError)
	err := fl.Parse([]string{"--", "-f", "-n", "100", "--since=1 hour ago"})
	require.NoError(t, err)

	err = cmd.Exec(context.Background(), fl)
	require.NoError(t, err)

	require.Len(t, *captured, 1)
	assert.Equal(t, []string{
		"journalctl",
		"--user",
		"-u",
		"cacheman@default.service",
		"-f",
		"-n",
		"100",
		"--since=1 hour ago",
	}, (*captured)[0])
}

func TestRestartInfoCmd(t *testing.T) {
	oldExecCommandContext := execCommandContext
	defer func() { execCommandContext = oldExecCommandContext }()

	const sampleJournal = `Oct 14 10:18:44 myhost systemd[123]: Stopped cacheman@default.service - Cacheman.
Oct 14 10:18:45 myhost systemd[123]: Started cacheman@default.service - Cacheman.
Oct 23 09:42:10 myhost systemd[123]: Stopped cacheman@default.service - Cacheman.
Oct 23 09:42:12 myhost systemd[123]: Started cacheman@default.service - Cacheman.
Oct 26 09:23:09 myhost systemd[123]: Stopped cacheman@default.service - Cacheman.
Oct 26 09:23:09 myhost systemd[123]: Started cacheman@default.service - Cacheman.
`

	var capturedArgs []string
	execCommandContext = func(ctx context.Context, name string, arg ...string) *exec.Cmd {
		capturedArgs = append([]string{name}, arg...)
		return exec.Command("echo", "-n", sampleJournal)
	}

	srv := &mockServicer{name: "Cacheman", serviceName: "cacheman@default"}
	cmd := NewRestartInfoCmd(root.NewRootCommand(), srv)

	spec := cmd.Spec()
	assert.Equal(t, "restart-info", spec.Name)
	assert.Contains(t, spec.Aliases, "restartinfo")
	assert.False(t, spec.RawArgs)

	buf := new(bytes.Buffer)
	cmd.out = buf

	fl := pflag.NewFlagSet("restart-info", pflag.ContinueOnError)
	cmd.RegisterFlags(fl)
	err := fl.Parse([]string{})
	require.NoError(t, err)

	err = cmd.Exec(context.Background(), fl)
	require.NoError(t, err)

	assert.Equal(t, []string{
		"journalctl",
		"--user",
		"-u",
		"cacheman@default.service",
		"--no-pager",
	}, capturedArgs)

	output := buf.String()
	assert.Contains(t, output, "Service: cacheman@default.service")
	assert.Contains(t, output, "Since: Oct 14 10:18:44")
	assert.Contains(t, output, "Restart count: 3")
	assert.Contains(t, output, "Started count: 3")
	assert.Contains(t, output, "Stopped count: 3")
	assert.Contains(t, output, "Most recent restart: Oct 26 09:23:09 (Stopped: Oct 26 09:23:09, Started: Oct 26 09:23:09)")
}

func TestParseRestartInfo_CleanRestarts(t *testing.T) {
	log := `Oct 20 08:00:00 host systemd[1]: Started cacheman@default.service - Cacheman.
Oct 21 09:00:00 host systemd[1]: Stopped cacheman@default.service - Cacheman.
Oct 21 09:00:02 host systemd[1]: Started cacheman@default.service - Cacheman.
Oct 22 10:00:00 host systemd[1]: Stopped cacheman@default.service - Cacheman.
Oct 22 10:00:05 host systemd[1]: Started cacheman@default.service - Cacheman.
`
	info := ParseRestartInfo(log, "cacheman@default.service")
	assert.Equal(t, "Oct 20 08:00:00", info.Since)
	assert.Equal(t, 3, info.StartedCount)
	assert.Equal(t, 2, info.StoppedCount)
	assert.Equal(t, 2, info.RestartCount)
	require.NotNil(t, info.LastRestart)
	assert.Equal(t, "Oct 22 10:00:05", info.LastRestart.StartedAt)
	assert.Equal(t, "Oct 22 10:00:00", info.LastRestart.StoppedAt)
}

func TestParseRestartInfo_CrashRestart(t *testing.T) {
	log := `Oct 20 08:00:00 host systemd[1]: Started cacheman@default.service - Cacheman.
Oct 21 09:00:00 host systemd[1]: cacheman@default.service: Main process exited, code=killed
Oct 21 09:00:02 host systemd[1]: Started cacheman@default.service - Cacheman.
`
	info := ParseRestartInfo(log, "cacheman@default.service")
	assert.Equal(t, "Oct 20 08:00:00", info.Since)
	assert.Equal(t, 2, info.StartedCount)
	assert.Equal(t, 0, info.StoppedCount)
	assert.Equal(t, 1, info.RestartCount)
	require.NotNil(t, info.LastRestart)
	assert.Equal(t, "Oct 21 09:00:02", info.LastRestart.StartedAt)
	assert.Empty(t, info.LastRestart.StoppedAt)
}

func TestParseRestartInfo_NoRestarts(t *testing.T) {
	log := `Oct 20 08:00:00 host systemd[1]: Started cacheman@default.service - Cacheman.
Oct 20 08:00:01 host cacheman[100]: Running cacheman...
`
	info := ParseRestartInfo(log, "cacheman@default.service")
	assert.Equal(t, "Oct 20 08:00:00", info.Since)
	assert.Equal(t, 1, info.StartedCount)
	assert.Equal(t, 0, info.StoppedCount)
	assert.Equal(t, 0, info.RestartCount)
	assert.Nil(t, info.LastRestart)
	assert.Contains(t, info.Format(), "Most recent restart: none")
}

func TestParseRestartInfo_LogsBeginHeader(t *testing.T) {
	log := `-- Logs begin at Wed 2026-10-14 10:18:44 PDT, end at Mon 2026-10-26 09:40:17 PDT. --
2026-10-14T10:18:45-07:00 host systemd[1]: Started cacheman@default.service - Cacheman.
`
	info := ParseRestartInfo(log, "cacheman@default.service")
	assert.Equal(t, "Wed 2026-10-14 10:18:44 PDT", info.Since)
	assert.Equal(t, 1, info.StartedCount)
	assert.Equal(t, 0, info.RestartCount)
}
