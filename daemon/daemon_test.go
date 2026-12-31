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

package daemon

import (
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/casgit"
	"github.com/google/abfs/shared/bindcas"
	"github.com/google/abfs/shared/entities"
)

func TestZeroExitCode_NoError(t *testing.T) {
	require := require.New(t)

	cmd := exec.Command("true")
	err := ForkDaemon(cmd)

	require.NoError(err, "should have no error after zero exit code")
}

func TestSetupDaemon_LogsPreservedOnClose(t *testing.T) {
	require := require.New(t)

	// Save original stdout/stderr to restore after the test
	origStdout := os.Stdout
	origStderr := os.Stderr
	origLogWriter := log.Writer()
	defer func() {
		os.Stdout = origStdout
		os.Stderr = origStderr
		log.SetOutput(origLogWriter)
	}()

	tmpFile, err := os.CreateTemp("", "daemon_test_log")
	require.NoError(err)
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer func() { _ = os.Remove(tmpPath) }()

	d, err := SetupDaemon(tmpPath)
	require.NoError(err)

	testMessage := "hello daemon logs!"
	_, _ = fmt.Fprintln(os.Stdout, testMessage)
	_, _ = fmt.Fprintln(os.Stderr, testMessage)
	log.Println(testMessage)

	err = d.Close()
	require.NoError(err)

	content, err := os.ReadFile(tmpPath)
	require.NoError(err)

	require.Contains(string(content), "hello daemon logs!")
}

func TestSwitch_ConcurrentFDAllocationDoesNotStealStdFDs(t *testing.T) {
	if os.Getenv("ABFS_TEST_DAEMON_SWITCH_CHILD") == "1" {
		logPath := os.Getenv("ABFS_TEST_DAEMON_LOG")
		sockPath := os.Getenv("ABFS_TEST_DAEMON_SOCK")
		donePath := os.Getenv("ABFS_TEST_DAEMON_DONE")

		d, err := SetupDaemon(logPath)
		if err != nil {
			os.Exit(2)
		}

		stopCh := make(chan struct{})
		startedReady := make(chan struct{})
		var readyOnce sync.Once
		var ops atomic.Int64
		var wg sync.WaitGroup
		errCh := make(chan error, 16)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stopCh:
						return
					default:
					}
					conn, err := net.Dial("unix", sockPath)
					if err != nil {
						errCh <- err
						return
					}
					if _, err := conn.Write([]byte("SOCKET_PAYLOAD\n")); err != nil {
						_ = conn.Close()
						errCh <- err
						return
					}
					buf := make([]byte, 3)
					if _, err := conn.Read(buf); err != nil || string(buf) != "ACK" {
						_ = conn.Close()
						errCh <- fmt.Errorf("unexpected socket read: %q, err=%v", string(buf), err)
						return
					}
					_ = conn.Close()
					if ops.Add(1) >= 32 {
						readyOnce.Do(func() { close(startedReady) })
					}
				}
			}()
		}

		<-startedReady
		d.Switch()
		targetAfter := ops.Load() + 32
		for ops.Load() < targetAfter && len(errCh) == 0 {
			// Let workers keep churning FDs right after Switch().
		}
		close(stopCh)
		wg.Wait()
		_ = d.Close()

		select {
		case err := <-errCh:
			_ = os.WriteFile(donePath, []byte(err.Error()), 0644)
			os.Exit(3)
		default:
			_ = os.WriteFile(donePath, []byte("OK"), 0644)
			os.Exit(0)
		}
	}

	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "daemon.log")
	sockPath := filepath.Join(tmpDir, "test.sock")
	donePath := filepath.Join(tmpDir, "done.txt")

	ln, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				buf := make([]byte, 64)
				if _, err := c.Read(buf); err == nil {
					_, _ = c.Write([]byte("ACK"))
				}
			}(conn)
		}
	}()

	cmd := exec.Command(os.Args[0], "-test.run=^TestSwitch_ConcurrentFDAllocationDoesNotStealStdFDs$")
	cmd.Env = append(os.Environ(),
		"ABFS_TEST_DAEMON_SWITCH_CHILD=1",
		"ABFS_TEST_DAEMON_LOG="+logPath,
		"ABFS_TEST_DAEMON_SOCK="+sockPath,
		"ABFS_TEST_DAEMON_DONE="+donePath,
	)
	require.NoError(t, ForkDaemon(cmd))
	var wstatus syscall.WaitStatus
	_, _ = syscall.Wait4(cmd.Process.Pid, &wstatus, 0, nil)

	statusBytes, err := os.ReadFile(donePath)
	require.NoError(t, err)
	require.Equal(t, "OK", string(statusBytes))

	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.NotContains(t, string(logBytes), "SOCKET_PAYLOAD", "socket traffic must never leak into the daemon log file via FD 1/2 reuse")
}

func TestSetupDaemon_StdoutCloseDoesNotHaltLogging(t *testing.T) {
	require := require.New(t)

	origStdout := os.Stdout
	origStderr := os.Stderr
	origLogWriter := log.Writer()
	defer func() {
		os.Stdout = origStdout
		os.Stderr = origStderr
		log.SetOutput(origLogWriter)
	}()

	tmpFile, err := os.CreateTemp("", "daemon_test_log")
	require.NoError(err)
	tmpPath := tmpFile.Name()
	require.NoError(tmpFile.Close())
	defer func() { _ = os.Remove(tmpPath) }()

	d, err := SetupDaemon(tmpPath)
	require.NoError(err)

	// Force-close the target console stdout to cause write errors on w.out.Write
	require.NoError(d.stdout.Close())

	testMessage := "log message even with closed console stdout"
	fmt.Println(testMessage)

	err = d.Close()
	require.NoError(err)

	content, err := os.ReadFile(tmpPath)
	require.NoError(err)

	require.Contains(string(content), "log message even with closed console stdout")
}

type fakeSnapshotCASFS struct {
	bindcas.CASFS
	hashes map[string]entities.Hash
}

func (f *fakeSnapshotCASFS) Hash(p string) (entities.Hash, error) {
	if h, ok := f.hashes[p]; ok {
		return h, nil
	}
	return entities.Hash{}, os.ErrNotExist
}

func TestSnapshotService_RemoveGitRepoAndMissingRepo(t *testing.T) {
	mountPoint := t.TempDir()
	fakeFS := &fakeSnapshotCASFS{
		hashes: map[string]entities.Hash{
			mountPoint: entities.EmptyDirHash,
		},
	}
	svc := &SnapshotService{
		casfs:      fakeFS,
		mountPoint: mountPoint,
		gitRepos:   make(map[string]*gitRepo),
	}

	svc.AddGitRepo("device/example/foo", binding.GitRepo{
		GitDir:     ".repo/projects/device/example/foo.git",
		ObjectsDir: ".repo/project-objects/device/example/foo.git/objects",
	})
	_, ok := svc.GetGitRepo("device/example/foo")
	require.True(t, ok)

	svc.RemoveGitRepo("device/example/foo")
	_, ok = svc.GetGitRepo("device/example/foo")
	require.False(t, ok)

	// Also verify that if a repo directory disappears on disk without an explicit RemoveGitRepo,
	// Snapshot skips and unregisters the removed repo instead of failing with ENOENT.
	svc.AddGitRepo("removed/on/disk", binding.GitRepo{
		GitDir:     ".repo/projects/removed/on/disk.git",
		ObjectsDir: ".repo/project-objects/removed/on/disk.git/objects",
	})
	snap, err := svc.Snapshot(t.Context())
	require.NoError(t, err)
	require.Empty(t, snap.GitRepos)
	_, ok = svc.GetGitRepo("removed/on/disk")
	require.False(t, ok)
}

func TestSnapRefs(t *testing.T) {
	require := require.New(t)

	mnt := t.TempDir()
	gitDirRel := ".git"
	gitDirAbs := filepath.Join(mnt, gitDirRel)
	require.NoError(os.MkdirAll(filepath.Join(gitDirAbs, "refs", "heads"), 0755))
	require.NoError(os.MkdirAll(filepath.Join(gitDirAbs, "refs", "remotes", "origin"), 0755))

	hashMain := entities.NewHash("2222222222222222222222222222222222222222")
	hashPacked := entities.NewHash("1111111111111111111111111111111111111111")
	hashDetached := entities.NewHash("3333333333333333333333333333333333333333")

	require.NoError(os.WriteFile(filepath.Join(gitDirAbs, "HEAD"), []byte(hashDetached.String()+"\n"), 0644))
	require.NoError(os.WriteFile(filepath.Join(gitDirAbs, "refs", "heads", "main"), []byte(hashMain.String()+"\n"), 0644))
	require.NoError(os.WriteFile(filepath.Join(gitDirAbs, "refs", "remotes", "origin", "HEAD"), []byte("ref: refs/heads/main\n"), 0644))
	packedContent := fmt.Sprintf("# pack-refs with: peeled fully-peeled sorted\n%s refs/tags/v1.0\n%s refs/heads/main\n", hashPacked, hashMain)
	require.NoError(os.WriteFile(filepath.Join(gitDirAbs, "packed-refs"), []byte(packedContent), 0644))

	svc := &SnapshotService{
		git:        casgit.New(nil),
		mountPoint: mnt,
	}

	refs, err := svc.snapRefs(&gitRepo{gitDir: gitDirRel})
	require.NoError(err)
	require.Equal([]entities.Hash{hashPacked, hashMain, hashDetached}, refs)
}
