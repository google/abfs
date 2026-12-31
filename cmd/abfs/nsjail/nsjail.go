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

package nsjail

import (
	"bytes"
	"context"
	"os"
	"os/exec"
)

func nsJailArgs(nsJailCfg string, extraArgs []string, command ...string) []string {
	args := []string{
		"--config", nsJailCfg,
		"-H", "android-build", // hostname
		"--env", "USER=nobody",
	}

	args = append(args, extraArgs...)
	args = append(args, "--")
	args = append(args, command...)
	return args
}

func NSJailCommand(nsJailBin, nsJailCfg string, extraArgs []string, command ...string) *exec.Cmd {
	args := nsJailArgs(nsJailCfg, extraArgs, command...)
	return exec.Command(nsJailBin, args...)
}

func NSJailCommandContext(ctx context.Context, nsJailBin, nsJailCfg string, extraArgs []string, command ...string) *exec.Cmd {
	args := nsJailArgs(nsJailCfg, extraArgs, command...)
	return exec.CommandContext(ctx, nsJailBin, args...)
}

func RunNSJail(nsJailBin, nsJailCfg string, opts []string, envVars []string, command ...string) (err error) {
	env := make([]string, 0, 2*len(envVars))
	for _, kv := range envVars {
		env = append(env, "--env", kv)
	}

	cmd := NSJailCommand(nsJailBin, nsJailCfg, append(opts, env...), command...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	return cmd.Run()
}

// RunNSJailCapture captures stdout but directs stderr to os.Stderr
func RunNSJailCapture(nsJailBin, nsJailCfg string, opts []string, command ...string) (stdout []byte, err error) {
	cmd := NSJailCommand(nsJailBin, nsJailCfg, opts, command...)
	stdOut := new(bytes.Buffer)
	cmd.Stdin = os.Stdin
	cmd.Stdout = stdOut
	cmd.Stderr = os.Stderr

	err = cmd.Run()
	return stdOut.Bytes(), err
}

// RunNSJailCaptureAll captures stderr and stdout
func RunNSJailCaptureAll(ctx context.Context, nsJailBin, nsJailCfg string, opts []string, command ...string) (stdout []byte, err error) {
	cmd := NSJailCommandContext(ctx, nsJailBin, nsJailCfg, opts, command...)

	return cmd.CombinedOutput()
}
