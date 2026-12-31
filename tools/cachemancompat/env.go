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

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	cachemanclient "github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/remote/grpc/server"
	"github.com/google/abfs/shared/remote/servers/inmemory"

	// The in-process remote server decodes uploaded objects to validate their links, so
	// the object types the runner writes (binding.BuildRequest, binding.WSSnapshot) must be
	// registered in this process; otherwise uploads never land and WaitFor times out.
	_ "github.com/google/abfs/binding"
)

const cachemanStartTimeout = 60 * time.Second

type remoteServer struct {
	addr string
	stop func()
}

func startRemoteServer() (*remoteServer, error) {
	lis, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		return nil, err
	}
	backend := inmemory.New()
	s, err := server.NewGRPCServer(&server.GRPCServerOpts{Server: backend})
	if err != nil {
		_ = lis.Close()
		_ = backend.Close()
		return nil, fmt.Errorf("create grpc server: %w", err)
	}
	go func() {
		if err := s.Serve(lis); err != nil {
			log.Printf("remote test server stopped: %v", err)
		}
	}()
	return &remoteServer{
		addr: lis.Addr().String(),
		stop: func() {
			s.GracefulStop()
			_ = backend.Close()
		},
	}, nil
}

// cachemanEnv is one cacheman process with its own ABFS base and cache directories.
type cachemanEnv struct {
	remote   *remoteServer
	baseDir  string
	cacheDir string
	// logPath is the debug log cacheman writes (config.LogDir/cacheman, see
	// CacheMan.setupLogPrinter); outPath captures its stdout and stderr (startup errors,
	// panics).
	logPath, outPath string
	proc             *exec.Cmd
	exited           chan struct{}
}

// logTailLines is how many of the last lines of each cacheman log a failure report shows.
// The logs are in the scratch directory, which is deleted unless -keep-tmp is given.
const logTailLines = 40

// logTail returns the last lines of the cacheman logs for a failure report.
func (e *cachemanEnv) logTail() string {
	var b strings.Builder
	for _, l := range []struct{ name, path string }{{"debug log", e.logPath}, {"stdout/stderr", e.outPath}} {
		data, err := os.ReadFile(l.path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			fmt.Fprintf(&b, "\n  (cacheman %s: %v)", l.name, err)
			continue
		}
		lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
		if len(lines) == 1 && lines[0] == "" {
			continue
		}
		lines = lines[max(0, len(lines)-logTailLines):]
		fmt.Fprintf(&b, "\n  --- last %d lines of the cacheman %s ---\n  %s", len(lines), l.name, strings.Join(lines, "\n  "))
	}
	return b.String()
}

// globalArgs are the flags every abfs invocation of this environment needs.
func (e *cachemanEnv) globalArgs() []string {
	return []string{"--instance", "default", "--auth-type", "none", "--disable-tls", instance.DefaultFlavor.DashedInstancesDir(), e.baseDir,
		"-c", e.cacheDir, "-t", "0", "-s", e.remote.addr}
}

func startCacheman(ctx context.Context, abfsBin, workDir string, remote *remoteServer) (*cachemanEnv, error) {
	e := &cachemanEnv{remote: remote, baseDir: filepath.Join(workDir, "base"), cacheDir: filepath.Join(workDir, "cache"),
		logPath: filepath.Join(workDir, "base", "default", "logs", "cacheman"), outPath: filepath.Join(workDir, "cacheman.out")}
	for _, d := range []string{filepath.Join(e.baseDir, "default"), filepath.Join(e.cacheDir, "tmp")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	logFile, err := os.Create(e.outPath)
	if err != nil {
		return nil, err
	}
	e.proc = exec.Command(abfsBin, append(e.globalArgs(), "cacheman", "run", "--debug")...)
	e.proc.Env = append(os.Environ(), "ABFS_BASE_DIR="+e.baseDir)
	// Do not leave cacheman running if this tool is killed (e.g. by a CI timeout). Pdeathsig
	// is Linux-only, and so is this tool; PR_SET_PDEATHSIG watches the OS thread that forked
	// the child, so keep that thread locked until the child exits.
	e.proc.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	e.proc.Stdout, e.proc.Stderr = logFile, logFile
	e.exited = make(chan struct{})
	started := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := e.proc.Start(); err != nil {
			_ = logFile.Close()
			started <- err
			return
		}
		started <- nil
		_ = e.proc.Wait()
		_ = logFile.Close()
		close(e.exited)
	}()
	if err := <-started; err != nil {
		return nil, err
	}
	cl := cachemanclient.NewHTTPClient(e.cacheDir)
	deadline := time.Now().Add(cachemanStartTimeout)
	for {
		err := cl.Ping()
		if err == nil {
			return e, nil
		}
		if time.Now().After(deadline) {
			e.stop()
			return nil, fmt.Errorf("cacheman (%s) did not answer within %s: %w%s", abfsBin, cachemanStartTimeout, err, e.logTail())
		}
		select {
		case <-e.exited:
			return nil, fmt.Errorf("cacheman (%s) exited during startup%s", abfsBin, e.logTail())
		case <-ctx.Done():
			e.stop()
			return nil, fmt.Errorf("waiting for cacheman (%s): %w", abfsBin, ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (e *cachemanEnv) stop() {
	if e.proc == nil || e.proc.Process == nil {
		return
	}
	_ = e.proc.Process.Signal(os.Interrupt)
	select {
	case <-e.exited:
	case <-time.After(30 * time.Second):
		_ = e.proc.Process.Kill()
		<-e.exited
	}
}
