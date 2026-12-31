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
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/pflag"

	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/root"
)

var execCommandContext = exec.CommandContext

// RestartEvent captures details about a service restart event.
type RestartEvent struct {
	Timestamp string
	StartedAt string
	StoppedAt string
}

// RestartInfo contains parsed statistics about service start, stop, and restart events.
type RestartInfo struct {
	Unit         string
	Since        string
	RestartCount int
	StartedCount int
	StoppedCount int
	LastRestart  *RestartEvent
	LastEvent    string
}

// Format formats the RestartInfo into a human-readable summary.
func (r *RestartInfo) Format() string {
	if r.StartedCount == 0 && r.StoppedCount == 0 {
		if r.Since != "" {
			return fmt.Sprintf("Service: %s\nSince: %s (earliest log record available due to journalctl limits)\nNo start or stop events recorded.\n", r.Unit, r.Since)
		}
		return fmt.Sprintf("Service: %s\nNo journal entries found.\n", r.Unit)
	}

	var sb strings.Builder
	_, _ = fmt.Fprintf(&sb, "Service: %s\n", r.Unit)
	_, _ = fmt.Fprintf(&sb, "Since: %s (earliest log record available due to journalctl limits)\n", r.Since)
	_, _ = fmt.Fprintf(&sb, "Restart count: %d\n", r.RestartCount)
	_, _ = fmt.Fprintf(&sb, "Started count: %d\n", r.StartedCount)
	_, _ = fmt.Fprintf(&sb, "Stopped count: %d\n", r.StoppedCount)

	if r.LastRestart != nil {
		if r.LastRestart.StoppedAt != "" {
			_, _ = fmt.Fprintf(&sb, "Most recent restart: %s (Stopped: %s, Started: %s)\n",
				r.LastRestart.StartedAt, r.LastRestart.StoppedAt, r.LastRestart.StartedAt)
		} else {
			_, _ = fmt.Fprintf(&sb, "Most recent restart: %s (Started: %s)\n",
				r.LastRestart.StartedAt, r.LastRestart.StartedAt)
		}
	} else {
		sb.WriteString("Most recent restart: none\n")
	}

	return sb.String()
}

// extractTimestamp attempts to extract the log timestamp from a journalctl output line.
func extractTimestamp(line string) string {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "-- Logs begin at ") {
		rest := strings.TrimPrefix(line, "-- Logs begin at ")
		if idx := strings.Index(rest, ","); idx != -1 {
			return strings.TrimSpace(rest[:idx])
		}
		if idx := strings.Index(rest, " --"); idx != -1 {
			return strings.TrimSpace(rest[:idx])
		}
		return strings.TrimSpace(rest)
	}

	fields := strings.Fields(line)
	if len(fields) == 0 {
		return ""
	}

	// Check for ISO timestamp (e.g., 2026-10-14T10:18:44-07:00).
	if strings.Contains(fields[0], "T") || (len(fields[0]) == 10 && strings.Count(fields[0], "-") == 2) {
		return fields[0]
	}

	// Traditional syslog format: Month Day HH:MM:SS (e.g. "Oct 14 10:18:44").
	if len(fields) >= 3 && strings.Contains(fields[2], ":") {
		return fields[0] + " " + fields[1] + " " + fields[2]
	}

	return fields[0]
}

// ParseRestartInfo parses journalctl logs for a unit and calculates restart count and timing.
func ParseRestartInfo(output string, unit string) *RestartInfo {
	info := &RestartInfo{
		Unit: unit,
	}

	lines := strings.Split(output, "\n")
	baseUnit := strings.TrimSuffix(unit, ".service")

	var (
		hasStarted        bool
		lastStopTimestamp string
		restarts          []RestartEvent
	)

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}

		ts := extractTimestamp(trimmed)
		if info.Since == "" && ts != "" && !strings.HasPrefix(trimmed, "-- ") {
			info.Since = ts
		} else if strings.HasPrefix(trimmed, "-- Logs begin at ") {
			info.Since = ts
		}

		isStart := strings.Contains(trimmed, "Started "+unit) || strings.Contains(trimmed, "Started "+baseUnit)
		isStop := strings.Contains(trimmed, "Stopped "+unit) || strings.Contains(trimmed, "Stopped "+baseUnit)

		if isStop {
			info.StoppedCount++
			lastStopTimestamp = ts
			info.LastEvent = fmt.Sprintf("Stopped at %s", ts)
		} else if isStart {
			info.StartedCount++
			info.LastEvent = fmt.Sprintf("Started at %s", ts)
			if hasStarted {
				event := RestartEvent{
					Timestamp: ts,
					StartedAt: ts,
					StoppedAt: lastStopTimestamp,
				}
				restarts = append(restarts, event)
				lastStopTimestamp = ""
			} else {
				if info.StoppedCount > 0 {
					event := RestartEvent{
						Timestamp: ts,
						StartedAt: ts,
						StoppedAt: lastStopTimestamp,
					}
					restarts = append(restarts, event)
					lastStopTimestamp = ""
				}
				hasStarted = true
			}
		}
	}

	info.RestartCount = len(restarts)
	if len(restarts) > 0 {
		info.LastRestart = &restarts[len(restarts)-1]
	}

	return info
}

// JournalCmd provides a command to inspect journalctl logs for a systemd service.
type JournalCmd struct {
	*root.RootCmd
	Servicer Servicer
	out      io.Writer
}

// NewJournalCmd creates a new JournalCmd for the given servicer.
func NewJournalCmd(rootCmd *root.RootCmd, servicer Servicer) *JournalCmd {
	return &JournalCmd{RootCmd: rootCmd, Servicer: servicer}
}

func (c *JournalCmd) Spec() cmd.CmdSpec {
	return cmd.CmdSpec{
		Name:            "journal",
		Usage:           "[journalctl flags]",
		Aliases:         []string{"journalctl"},
		Desc:            fmt.Sprintf("Run journalctl for the %s service.", c.Servicer.Name()),
		ProviderInjects: []any{c.Servicer},
		RawArgs:         true,
	}
}

func (c *JournalCmd) RegisterFlags(fl *pflag.FlagSet) {
}

func (c *JournalCmd) Exec(ctx context.Context, fl *pflag.FlagSet) error {
	unit := c.Servicer.Service().Name + ".service"

	// Detect help manually so that it doesn't pass through to journalctl.
	for _, arg := range fl.Args() {
		if arg == "-h" || arg == "--help" {
			if fl.Usage != nil {
				fl.Usage()
				return nil
			}
		}
	}

	args := []string{"--user", "-u", unit}
	args = append(args, fl.Args()...)
	cmd := execCommandContext(ctx, "journalctl", args...)
	cmd.Stdin = os.Stdin
	if c.out != nil {
		cmd.Stdout = c.out
	} else {
		cmd.Stdout = os.Stdout
	}
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// RestartInfoCmd provides a command to display a summary of service restarts.
type RestartInfoCmd struct {
	*root.RootCmd
	Servicer Servicer
	out      io.Writer
}

// NewRestartInfoCmd creates a new RestartInfoCmd for the given servicer.
func NewRestartInfoCmd(rootCmd *root.RootCmd, servicer Servicer) *RestartInfoCmd {
	return &RestartInfoCmd{RootCmd: rootCmd, Servicer: servicer}
}

func (c *RestartInfoCmd) Spec() cmd.CmdSpec {
	return cmd.CmdSpec{
		Name:            "restart-info",
		Usage:           "",
		Aliases:         []string{"restartinfo"},
		Desc:            fmt.Sprintf("Display restart summary for the %s service.", c.Servicer.Name()),
		ProviderInjects: []any{c.Servicer},
	}
}

func (c *RestartInfoCmd) RegisterFlags(fl *pflag.FlagSet) {
}

func (c *RestartInfoCmd) Exec(ctx context.Context, fl *pflag.FlagSet) error {
	unit := c.Servicer.Service().Name + ".service"

	args := []string{"--user", "-u", unit, "--no-pager"}
	cmd := execCommandContext(ctx, "journalctl", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to run journalctl: %w\n%s", err, string(output))
	}
	info := ParseRestartInfo(string(output), unit)
	out := c.out
	if out == nil {
		out = os.Stdout
	}
	_, err = fmt.Fprint(out, info.Format())
	return err
}
