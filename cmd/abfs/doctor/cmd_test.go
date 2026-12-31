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

package doctor

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/daemon"
	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/instance"
	abfsversion "github.com/google/abfs/shared/version"
)

func startMockCachemanServer(t *testing.T, cacheDir string, handler http.Handler) {
	socketPath := filepath.Join(cacheDir, "http.socket")
	l, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = l.Close()
	})
}

func TestCheckCachemanRemoteOK_LocalOnly(t *testing.T) {
	doc := NewDoctor(&instance.Instance{
		Config: &instance.Config{
			LocalOnly: true,
			CacheDir:  t.TempDir(),
		},
	})
	err := doc.checkCachemanRemoteOK()
	require.NoError(t, err)
}

func TestCheckCachemanRemoteOK_Healthy(t *testing.T) {
	cacheDir := t.TempDir()
	mux := http.NewServeMux()
	mux.HandleFunc("/remote-ok", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(true)
	})
	startMockCachemanServer(t, cacheDir, mux)

	doc := NewDoctor(&instance.Instance{
		Config: &instance.Config{
			CacheDir: cacheDir,
		},
	})
	err := doc.checkCachemanRemoteOK()
	require.NoError(t, err)
}

func TestCheckCachemanRemoteOK_RemoteConnectionFailure(t *testing.T) {
	cacheDir := t.TempDir()
	mux := http.NewServeMux()
	mux.HandleFunc("/remote-ok", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode("remote connection unhealthy: connection refused")
	})
	startMockCachemanServer(t, cacheDir, mux)

	doc := NewDoctor(&instance.Instance{
		Config: &instance.Config{
			CacheDir: cacheDir,
		},
	})
	err := doc.checkCachemanRemoteOK()
	require.Error(t, err)
	require.Contains(t, err.Error(), "Cacheman reported a remote connection failure")
	require.Contains(t, err.Error(), "Check network connectivity")
}

func TestCheckCachemanRemoteOK_IncludesTailLog(t *testing.T) {
	cacheDir := t.TempDir()
	mux := http.NewServeMux()
	mux.HandleFunc("/remote-ok", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode("remote connection unhealthy: connection refused")
	})
	startMockCachemanServer(t, cacheDir, mux)

	doc := NewDoctor(&instance.Instance{
		Config: &instance.Config{
			CacheDir: cacheDir,
		},
	})
	doc.TailLogFn = func() string {
		return "sample cacheman tail log output"
	}
	err := doc.checkCachemanRemoteOK()
	require.Error(t, err)
	require.Contains(t, err.Error(), "Please inspect the log context below:")
	require.Contains(t, err.Error(), "sample cacheman tail log output")
}

func TestPreflightCheck_DaemonSkipped(t *testing.T) {
	t.Setenv(daemon.ABFSDaemonEnvVar, "1")
	// If daemon check was not present, passing nil instance would panic.
	if err := PreflightCheck(nil); err != nil {
		t.Fatalf("expected nil error when daemon is running, got: %v", err)
	}
}

func TestPreflightCheck_WSMountDaemonSkipped(t *testing.T) {
	t.Setenv(daemon.ABFSWSMountDaemonEnvVar, "1")
	// If daemon check was not present, passing nil instance would panic.
	if err := PreflightCheck(nil); err != nil {
		t.Fatalf("expected nil error when daemon is running, got: %v", err)
	}
}

func TestDoctor_IsSkipped_GranularAndGroups(t *testing.T) {
	t.Run("SkipInterfaceVersion group alias", func(t *testing.T) {
		doc := NewDoctor(nil).Skip(CheckInterfaceVersion)
		require.True(t, doc.IsSkipped(CheckInterfaceVersion))
		require.True(t, doc.IsSkipped(CheckCachemanCompatibility))
		require.True(t, doc.IsSkipped(CheckCASFSCompatibility))
		require.False(t, doc.IsSkipped(CheckCASFSModule))
		require.False(t, doc.IsSkipped(CheckCachemanStatus))
		require.False(t, doc.IsSkipped(CheckCachemanRemote))
		require.False(t, doc.IsSkipped(CheckServer))
	})

	t.Run("SkipRemote group alias", func(t *testing.T) {
		doc := NewDoctor(nil).Skip(CheckRemote)
		require.True(t, doc.IsSkipped(CheckCachemanRemote))
		require.True(t, doc.IsSkipped(CheckServer))
		require.False(t, doc.IsSkipped(CheckCachemanStatus))
	})

	t.Run("SkipCacheman and SkipCASFS group aliases", func(t *testing.T) {
		doc := NewDoctor(nil).Skip(CheckCacheman)
		require.True(t, doc.IsSkipped(CheckCachemanStatus))
		require.True(t, doc.IsSkipped(CheckCachemanCompatibility))
		require.True(t, doc.IsSkipped(CheckCachemanRemote))
		require.False(t, doc.IsSkipped(CheckCASFSModule))

		docCASFS := NewDoctor(nil).Skip(CheckCASFS)
		require.True(t, docCASFS.IsSkipped(CheckCASFSModule))
		require.True(t, docCASFS.IsSkipped(CheckCASFSCompatibility))
		require.True(t, docCASFS.IsSkipped(CheckCASFSUpstream))
		require.False(t, docCASFS.IsSkipped(CheckMountProviderPing))
		require.False(t, docCASFS.IsSkipped(CheckCachemanStatus))

		docCASFSMod := NewDoctor(nil).Skip(CheckCASFSModule)
		require.True(t, docCASFSMod.IsSkipped(CheckCASFSModule))
		require.True(t, docCASFSMod.IsSkipped(CheckCASFSCompatibility))
		require.False(t, docCASFSMod.IsSkipped(CheckCASFSUpstream))
		require.False(t, docCASFSMod.IsSkipped(CheckMountProviderPing))
	})

	t.Run("SkipMountProviderPing, SkipMounts, and SkipProviderPing aliases", func(t *testing.T) {
		docMount := NewDoctor(nil).Skip(CheckMountProviderPing)
		require.True(t, docMount.IsSkipped(CheckMountProviderPing))
		require.False(t, docMount.IsSkipped(CheckCASFSUpstream))

		docMounts := NewDoctor(nil).Skip(CheckMounts)
		require.True(t, docMounts.IsSkipped(CheckMountProviderPing))

		docPing := NewDoctor(nil).Skip(CheckProviderPing)
		require.True(t, docPing.IsSkipped(CheckMountProviderPing))
	})
}

func TestDoctor_Check_SkipInterfaceVersionAndOtherChecks(t *testing.T) {
	cacheDir := t.TempDir()
	mux := http.NewServeMux()
	// Serve an incompatible (0.0.1) interface version on /interface-version
	mux.HandleFunc("/interface-version", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"implemented": "0.0.1",
			"required":    "999.0.0",
		})
	})
	mux.HandleFunc("/remote-ok", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(true)
	})
	startMockCachemanServer(t, cacheDir, mux)

	inst := &instance.Instance{
		Config: &instance.Config{
			LocalOnly: true,
			CacheDir:  cacheDir,
			FSType:    instance.CASFSTypeKmod,
		},
	}
	// Skip CASFS module check since we don't know if it is loaded
	// Without skipping interface-version, Check fails on checkCachemanCompatibility
	// Don't ping the host's actual mounts.
	noMounts := func() ([]string, error) { return nil, nil }

	docFail := NewDoctor(inst).Skip(CheckCachemanStatus, CheckCASFSModule, CheckCASFSUpstream)
	docFail.ActiveMountsFn = noMounts
	err := docFail.Check()
	require.Error(t, err)
	require.Contains(t, err.Error(), "interface version")

	// With CheckInterfaceVersion skipped, Check succeeds
	docPass := NewDoctor(inst).Skip(CheckCachemanStatus, CheckCASFSModule, CheckCASFSUpstream, CheckInterfaceVersion)
	docPass.ActiveMountsFn = noMounts
	require.NoError(t, docPass.Check())

	// PreflightCheck with variadic CheckName arguments also succeeds
	err = PreflightCheck(inst, CheckCachemanStatus, CheckCASFSModule, CheckCASFSUpstream, CheckInterfaceVersion)
	require.NoError(t, err)
}

func TestParseCheckName(t *testing.T) {
	for _, valid := range ValidCheckNames() {
		parsed, err := ParseCheckName(string(valid))
		require.NoError(t, err)
		require.Equal(t, valid, parsed)
	}

	parsed, err := ParseCheckName("  INTERFACE-VERSION ")
	require.NoError(t, err)
	require.Equal(t, CheckInterfaceVersion, parsed)

	_, err = ParseCheckName("non-existent-check")
	require.Error(t, err)
	require.Contains(t, err.Error(), "unknown doctor check")
}

func TestCheckActiveMountsProviderPing_NoMounts(t *testing.T) {
	doc := NewDoctor(nil)
	doc.ActiveMountsFn = func() ([]string, error) {
		return []string{}, nil
	}
	err := doc.checkActiveMountsProviderPing()
	require.NoError(t, err)
}

func TestCheckActiveMountsProviderPing_Success(t *testing.T) {
	doc := NewDoctor(nil)
	pinged := make(map[string]bool)
	doc.ActiveMountsFn = func() ([]string, error) {
		return []string{"/tmp/workspace1", "/tmp/workspace2"}, nil
	}
	doc.PingMountFn = func(mnt string) error {
		pinged[mnt] = true
		return nil
	}
	err := doc.checkActiveMountsProviderPing()
	require.NoError(t, err)
	require.True(t, pinged["/tmp/workspace1"])
	require.True(t, pinged["/tmp/workspace2"])
}

func TestCheckActiveMountsProviderPing_Failure(t *testing.T) {
	doc := NewDoctor(nil)
	doc.ActiveMountsFn = func() ([]string, error) {
		return []string{"/tmp/workspace1", "/tmp/workspace2"}, nil
	}
	doc.PingMountFn = func(mnt string) error {
		if mnt == "/tmp/workspace2" {
			return errors.New("connection refused")
		}
		return nil
	}
	err := doc.checkActiveMountsProviderPing()
	require.Error(t, err)
	require.Contains(t, err.Error(), "/tmp/workspace2")
	require.Contains(t, err.Error(), "connection refused")
	require.Contains(t, err.Error(), "provider ping failed for one or more active mounts")
}

func TestCheckActiveMountsProviderPing_ListError(t *testing.T) {
	doc := NewDoctor(nil)
	doc.ActiveMountsFn = func() ([]string, error) {
		return nil, errors.New("procfs unreadable")
	}
	err := doc.checkActiveMountsProviderPing()
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to list active ABFS mounts")
}

func TestDoctor_Check_IncludesMountProviderPing(t *testing.T) {
	inst := &instance.Instance{
		Config: &instance.Config{
			LocalOnly: true,
			CacheDir:  t.TempDir(),
			FSType:    instance.CASFSTypeKmod,
		},
	}
	doc := NewDoctor(inst).Skip(CheckCachemanStatus, CheckCachemanCompatibility, CheckCASFSModule, CheckCASFSCompatibility, CheckCASFSUpstream, CheckServer)
	pingCalled := false
	doc.ActiveMountsFn = func() ([]string, error) {
		return []string{"/mnt/ws"}, nil
	}
	doc.PingMountFn = func(mnt string) error {
		pingCalled = true
		return nil
	}
	require.NoError(t, doc.Check())
	require.True(t, pingCalled)
}

func TestPreflightCheck_SkipsMountProviderPing(t *testing.T) {
	inst := &instance.Instance{
		Config: &instance.Config{
			LocalOnly: true,
			CacheDir:  t.TempDir(),
			FSType:    instance.CASFSTypeKmod,
		},
	}
	// PreflightCheck should skip CheckMountProviderPing by default
	err := PreflightCheck(inst, CheckCachemanStatus, CheckCachemanCompatibility, CheckCASFSModule, CheckCASFSCompatibility, CheckCASFSUpstream, CheckServer)
	require.NoError(t, err)
}

func runDoctorCompatibilityWithStats(t *testing.T, stats protocol.CacheManStats) (string, string) {
	t.Helper()
	cacheDir := t.TempDir()
	mux := http.NewServeMux()
	mux.HandleFunc("/interface-version", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"implemented": abfsversion.CachemanABFSImplementedVersion,
			"required":    abfsversion.CachemanABFSRequiredVersion,
		})
	})
	mux.HandleFunc("/stats", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		stats.FetchBlobs = &protocol.QueueStat{}
		stats.FetchTrees = &protocol.QueueStat{}
		stats.FetchObjects = &protocol.QueueStat{}
		stats.FetchARIs = &protocol.QueueStat{}
		stats.FetchCASBlobs = &protocol.QueueStat{}
		stats.FetchMaps = &protocol.QueueStat{}
		_ = json.NewEncoder(w).Encode(stats)
	})
	startMockCachemanServer(t, cacheDir, mux)

	doc := NewDoctor(&instance.Instance{
		Config: &instance.Config{LocalOnly: true, CacheDir: cacheDir},
	})

	origStdout, origStderr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	require.NoError(t, err)
	errR, errW, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout, os.Stderr = outW, errW
	t.Cleanup(func() {
		os.Stdout, os.Stderr = origStdout, origStderr
	})

	checkErr := doc.checkCachemanCompatibility()
	require.NoError(t, outW.Close())
	require.NoError(t, errW.Close())
	os.Stdout, os.Stderr = origStdout, origStderr

	outBytes, err := io.ReadAll(outR)
	require.NoError(t, err)
	require.NoError(t, outR.Close())
	errBytes, err := io.ReadAll(errR)
	require.NoError(t, err)
	require.NoError(t, errR.Close())
	require.NoError(t, checkErr)
	return string(outBytes), string(errBytes)
}

func TestDoctor_CheckCachemanCompatibility_SurfacesMountScanIssues(t *testing.T) {
	out, _ := runDoctorCompatibilityWithStats(t, protocol.CacheManStats{
		MountScanIssues: []protocol.MountScanIssue{
			{
				MountID:             "/mnt/broken-ws",
				ConsecutiveFailures: 3,
				LastError:           "permission denied on root",
			},
		},
	})
	require.Contains(t, out, "One or more ABFS mounts reported keep-alive scan failures:")
	require.Contains(t, out, "- /mnt/broken-ws: 3 consecutive keep-alive scan failures (last error: permission denied on root)")
	require.Contains(t, out, "abfs remount <mount-point>")
}

func TestDoctor_CheckCachemanCompatibility_SurfacesDAGSyncIssues(t *testing.T) {
	t.Run("WarnsOnStderrForFailedLinkBuildAndBlockedOrFailedRefs", func(t *testing.T) {
		out, errOut := runDoctorCompatibilityWithStats(t, protocol.CacheManStats{
			PushObjects: protocol.PushGroupStat{FailedLinkBuild: 2},
			PushRefs:    protocol.PushGroupStat{Blocked: 3, Failed: 1},
		})
		require.Empty(t, out)
		require.Contains(t, errOut, "Cacheman dagsync reported push/ref issues:")
		require.Contains(t, errOut, "- 2 node(s) in failed-link-building state")
		require.Contains(t, errOut, "- 3 blocked ref update(s)")
		require.Contains(t, errOut, "- 1 failed ref update(s)")
		require.Contains(t, errOut, "Inspect `abfs cacheman tail` or `abfs cacheman stats` for details.")
	})

	t.Run("WarnsOnNonRefFailedPushes", func(t *testing.T) {
		out, errOut := runDoctorCompatibilityWithStats(t, protocol.CacheManStats{
			PushBlobs:   protocol.PushGroupStat{Failed: 1},
			PushObjects: protocol.PushGroupStat{Failed: 2},
			PushRefs:    protocol.PushGroupStat{Blocked: 1},
		})
		require.Empty(t, out)
		require.Contains(t, errOut, "- 3 failed push node(s)")
		require.Contains(t, errOut, "- 1 blocked ref update(s)")
	})

	t.Run("IgnoresBlockedRefsWithoutFailures", func(t *testing.T) {
		out, errOut := runDoctorCompatibilityWithStats(t, protocol.CacheManStats{
			PushRefs: protocol.PushGroupStat{Blocked: 3},
		})
		require.Empty(t, out)
		require.Empty(t, errOut)
	})

	t.Run("IgnoresCumulativeBrokenLinksOnly", func(t *testing.T) {
		out, errOut := runDoctorCompatibilityWithStats(t, protocol.CacheManStats{
			OverallPushStat: protocol.OverallPushStat{BrokenLinks: 42},
		})
		require.Empty(t, out)
		require.Empty(t, errOut)
	})
}

func TestCheckActiveMountsProviderPing_WorkspaceStatus(t *testing.T) {
	t.Run("TmpWSAndHealthyWS_Pass", func(t *testing.T) {
		doc := NewDoctor(nil)
		doc.ActiveMountsFn = func() ([]string, error) {
			return []string{"/tmp/tmp-ws", "/tmp/healthy-ws"}, nil
		}
		doc.PingMountFn = func(mnt string) error {
			return nil
		}
		doc.MountWSStatusFn = func(mnt string) (*binding.WorkspaceStatus, error) {
			if mnt == "/tmp/tmp-ws" {
				// GET /ws on a --tmp-ws mount returns JSON null -> empty WorkspaceStatus{}.
				return &binding.WorkspaceStatus{}, nil
			}
			return &binding.WorkspaceStatus{
				Name: "my-ws",
				Path: mnt,
			}, nil
		}
		require.NoError(t, doc.checkActiveMountsProviderPing())
	})

	t.Run("WorkspaceSyncError_Reported", func(t *testing.T) {
		doc := NewDoctor(nil)
		doc.ActiveMountsFn = func() ([]string, error) {
			return []string{"/tmp/tmp-ws", "/tmp/broken-ws"}, nil
		}
		doc.PingMountFn = func(mnt string) error {
			return nil
		}
		doc.MountWSStatusFn = func(mnt string) (*binding.WorkspaceStatus, error) {
			if mnt == "/tmp/tmp-ws" {
				return &binding.WorkspaceStatus{}, nil
			}
			return &binding.WorkspaceStatus{
				Name:          "broken-ws",
				Path:          mnt,
				LastSyncError: "object link validation failed: missing 2 links",
			}, nil
		}
		err := doc.checkActiveMountsProviderPing()
		require.Error(t, err)
		require.Contains(t, err.Error(), "workspace sync failed for one or more active mounts:")
		require.Contains(t, err.Error(), `- /tmp/broken-ws (workspace "broken-ws"): object link validation failed: missing 2 links`)
		require.NotContains(t, err.Error(), "/tmp/tmp-ws")
	})
}
