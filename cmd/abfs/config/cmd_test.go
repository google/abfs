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

package config

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/google/abfs/editor"
	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/root"
	"github.com/google/abfs/shared/instance"
)

func setupTestConfigCmd(t *testing.T) (*configCmd, string) {
	t.Helper()
	dir := t.TempDir()
	configFile := filepath.Join(dir, "config")
	inst := &instance.Instance{
		Name:          "test",
		Dir:           dir,
		ConfigFile:    configFile,
		DefaultConfig: instance.DefaultConfig(dir),
		RemoteConfig:  &instance.ConfigOptional{},
		LocalConfig:   &instance.ConfigOptional{},
		FlagsConfig:   &instance.ConfigOptional{},
	}
	c := NewCmd(root.NewRootCommand())
	c.ConfigProvider = &cmd.ConfigProvider{
		Instance: inst,
		Config:   inst.DefaultConfig.Clone(),
	}
	return c, configFile
}

func mockEditor(t *testing.T, fn func(editedFilePath string) error) {
	t.Helper()
	oldExec := editor.ExecCommand
	t.Cleanup(func() {
		editor.ExecCommand = oldExec
	})
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "mock-editor")

	editor.ExecCommand = func(name string, arg ...string) *exec.Cmd {
		if name == "mock-editor" && len(arg) > 0 {
			filePath := arg[len(arg)-1]
			if err := fn(filePath); err != nil {
				return exec.Command("false")
			}
			return exec.Command("true")
		}
		return oldExec(name, arg...)
	}
}

func TestEditConfig_Success(t *testing.T) {
	require := require.New(t)
	c, configFile := setupTestConfigCmd(t)

	initialContent := "# existing comment\ncache-dir: /old/cache\n"
	require.NoError(os.WriteFile(configFile, []byte(initialContent), 0600))

	var editorSawPath string
	var editorSawContent string
	newContent := "# existing comment\ncache-dir: /new/cache\nfs: kmod\n"

	mockEditor(t, func(editedFilePath string) error {
		editorSawPath = editedFilePath
		data, err := os.ReadFile(editedFilePath)
		if err != nil {
			return err
		}
		editorSawContent = string(data)
		return os.WriteFile(editedFilePath, []byte(newContent), 0600)
	})

	c.edit = true
	fl := pflag.NewFlagSet("config", pflag.ContinueOnError)
	c.RegisterFlags(fl)
	require.NoError(fl.Parse([]string{"-e"}))

	require.NoError(c.Exec(context.Background(), fl))

	// Editor must edit a temporary copy, not the original configFile directly
	require.NotEqual(configFile, editorSawPath)
	require.Equal(initialContent, editorSawContent)

	// Final config file should have the new content
	finalData, err := os.ReadFile(configFile)
	require.NoError(err)
	require.Equal(newContent, string(finalData))

	// No leftover temp files in dir
	entries, err := os.ReadDir(filepath.Dir(configFile))
	require.NoError(err)
	require.Len(entries, 1)
	require.Equal("config", entries[0].Name())
}

func TestEditConfig_InvalidConfigPreservesOriginal(t *testing.T) {
	require := require.New(t)
	c, configFile := setupTestConfigCmd(t)

	initialContent := "cache-dir: /original/cache\n"
	require.NoError(os.WriteFile(configFile, []byte(initialContent), 0600))

	// Case 1: Unknown field, user aborts on re-open by leaving file unchanged (:q)
	callCount := 0
	mockEditor(t, func(editedFilePath string) error {
		callCount++
		if callCount == 1 {
			return os.WriteFile(editedFilePath, []byte("unknown-option: true\n"), 0600)
		}
		// Second call (re-opened with error banner): leave file unmodified to abort
		return nil
	})

	c.edit = true
	err := c.run(context.Background())
	require.Error(err)
	require.Contains(err.Error(), "invalid config")
	require.Equal(2, callCount)

	// Original file must remain intact
	data, err := os.ReadFile(configFile)
	require.NoError(err)
	require.Equal(initialContent, string(data))

	// Rejected file must contain the unapplied edits without the error header
	rejectedData, err := os.ReadFile(configFile + ".rejected")
	require.NoError(err)
	require.Equal("unknown-option: true\n", string(rejectedData))

	// Case 2: Invalid semantic config (rbe-as-cas without rbe-instance), aborting with :cq (editor error on retry)
	callCount = 0
	mockEditor(t, func(editedFilePath string) error {
		callCount++
		if callCount == 1 {
			return os.WriteFile(editedFilePath, []byte("rbe-as-cas: true\n"), 0600)
		}
		return os.ErrInvalid
	})

	err = c.run(context.Background())
	require.Error(err)
	require.Contains(err.Error(), "invalid config")
	require.Equal(2, callCount)

	// Original file must still remain intact
	data, err = os.ReadFile(configFile)
	require.NoError(err)
	require.Equal(initialContent, string(data))

	// Rejected file updated with latest unapplied edits
	rejectedData, err = os.ReadFile(configFile + ".rejected")
	require.NoError(err)
	require.Equal("rbe-as-cas: true\n", string(rejectedData))
}

func TestEditConfig_ReopenAndFix(t *testing.T) {
	require := require.New(t)
	c, configFile := setupTestConfigCmd(t)

	initialContent := "cache-dir: /old/cache\n"
	require.NoError(os.WriteFile(configFile, []byte(initialContent), 0600))

	callCount := 0
	var secondCallSawHeader bool

	mockEditor(t, func(editedFilePath string) error {
		callCount++
		if callCount == 1 {
			// Introduce a typo on first edit
			return os.WriteFile(editedFilePath, []byte("cahce-dir: /fixed/cache\n"), 0600)
		}
		// Second call: verify error banner is present at top of file, fix typo while leaving banner intact
		data, err := os.ReadFile(editedFilePath)
		if err != nil {
			return err
		}
		content := string(data)
		secondCallSawHeader = strings.Contains(content, "VALIDATION ERROR")
		fixed := strings.ReplaceAll(content, "cahce-dir:", "cache-dir:")
		return os.WriteFile(editedFilePath, []byte(fixed), 0600)
	})

	c.edit = true
	require.NoError(c.run(context.Background()))
	require.Equal(2, callCount)
	require.True(secondCallSawHeader)

	// Final config file should have the fixed config with the error header stripped
	finalData, err := os.ReadFile(configFile)
	require.NoError(err)
	require.Equal("cache-dir: /fixed/cache\n", string(finalData))

	// Any previous .rejected file should be cleaned up on success
	_, err = os.Stat(configFile + ".rejected")
	require.True(os.IsNotExist(err))
}

func TestEditConfig_NewFile(t *testing.T) {
	require := require.New(t)
	c, configFile := setupTestConfigCmd(t)

	newContent := "local-only: true\n"
	mockEditor(t, func(editedFilePath string) error {
		return os.WriteFile(editedFilePath, []byte(newContent), 0600)
	})

	c.edit = true
	require.NoError(c.run(context.Background()))

	data, err := os.ReadFile(configFile)
	require.NoError(err)
	require.Equal(newContent, string(data))
}

func TestEditConfig_MutuallyExclusiveFlags(t *testing.T) {
	require := require.New(t)
	c, _ := setupTestConfigCmd(t)

	fl := pflag.NewFlagSet("config", pflag.ContinueOnError)
	c.RegisterFlags(fl)
	require.NoError(fl.Parse([]string{"-e", "-w"}))

	err := c.Exec(context.Background(), fl)
	require.Error(err)
	require.Contains(err.Error(), "Only one of")
}

func TestEditConfig_VimSyntaxAndAutocomplete(t *testing.T) {
	require := require.New(t)
	c, configFile := setupTestConfigCmd(t)

	oldExec := editor.ExecCommand
	t.Cleanup(func() {
		editor.ExecCommand = oldExec
	})
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "vim")

	var capturedArgs []string
	var vimScriptContent string

	editor.ExecCommand = func(name string, arg ...string) *exec.Cmd {
		if name == "vim" {
			capturedArgs = append([]string{}, arg...)
			for i := 0; i < len(arg)-1; i++ {
				if arg[i] == "-S" {
					data, err := os.ReadFile(arg[i+1])
					if err == nil {
						vimScriptContent = string(data)
					}
				}
			}
			targetFile := arg[len(arg)-1]
			_ = os.WriteFile(targetFile, []byte("cache-dir: /tmp/vim-test\n"), 0600)
			return exec.Command("true")
		}
		return oldExec(name, arg...)
	}

	c.edit = true
	require.NoError(c.run(context.Background()))

	require.GreaterOrEqual(len(capturedArgs), 3)
	require.Equal("-S", capturedArgs[0])
	require.True(filepath.Ext(capturedArgs[len(capturedArgs)-1]) == ".yaml")

	require.Contains(vimScriptContent, "setlocal filetype=yaml")
	require.Contains(vimScriptContent, "setlocal iskeyword+=-,.")
	require.Contains(vimScriptContent, "function! AbfsConfigComplete(findstart, base) abort")
	require.Contains(vimScriptContent, "'key': 'cache-dir'")
	require.Contains(vimScriptContent, "'key': 'fs'")
	require.Contains(vimScriptContent, "'word': 'kmod'")

	// Ensure all temporary .vim, .dict, and .yaml files were cleaned up
	entries, err := os.ReadDir(filepath.Dir(configFile))
	require.NoError(err)
	require.Len(entries, 1)
	require.Equal("config", entries[0].Name())
}

func execConfigCmd(t *testing.T, c *configCmd, cliArgs ...string) (string, error) {
	t.Helper()
	fl := pflag.NewFlagSet("config", pflag.ContinueOnError)
	c.RegisterFlags(fl)
	if err := fl.Parse(cliArgs); err != nil {
		return "", err
	}

	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	defer func() {
		_ = w.Close()
		_ = r.Close()
		os.Stdout = oldStdout
	}()

	execErr := c.Exec(context.Background(), fl)
	_ = w.Close()
	os.Stdout = oldStdout

	out, readErr := io.ReadAll(r)
	require.NoError(t, readErr)
	return string(out), execErr
}

func TestReadSpecificConfigKey_TypesAndUnset(t *testing.T) {
	require := require.New(t)

	c, _ := setupTestConfigCmd(t)
	c.Config.RemoteServers = []string{"abfs-1.example.com:443", "abfs-2.example.com:443"}
	c.Config.TunnelPorts = []int{22000, 22001}
	c.Config.CacheDir = "/custom/cache"
	c.Config.FSType = instance.CASFSTypeKmod
	c.Config.AuthType = instance.AuthTypeGCPSA
	c.Config.FetchTimeout = 5 * time.Minute
	c.Config.MaxMounts = 25
	c.Config.LocalOnly = false
	c.Config.EnableIndex = true
	c.Config.SetupPSIMem = 12.5
	c.Config.SyncBranch = map[string]string{
		"other": "git_other-abfs",
		"main":  "git_main-abfs",
	}

	out, err := execConfigCmd(t, c, "remote-servers")
	require.NoError(err)
	require.Equal("abfs-1.example.com:443\nabfs-2.example.com:443\n", out)

	out, err = execConfigCmd(t, c, "tunnel-ports")
	require.NoError(err)
	require.Equal("22000\n22001\n", out)

	out, err = execConfigCmd(t, c, "cache-dir")
	require.NoError(err)
	require.Equal("/custom/cache\n", out)

	out, err = execConfigCmd(t, c, "fs")
	require.NoError(err)
	require.Equal("kmod\n", out)

	out, err = execConfigCmd(t, c, "auth-type")
	require.NoError(err)
	require.Equal("gcpsa\n", out)

	out, err = execConfigCmd(t, c, "fetch-timeout")
	require.NoError(err)
	require.Equal("5m0s\n", out)

	out, err = execConfigCmd(t, c, "max-mounts")
	require.NoError(err)
	require.Equal("25\n", out)

	out, err = execConfigCmd(t, c, "local-only")
	require.NoError(err)
	require.Equal("false\n", out)

	out, err = execConfigCmd(t, c, "enable-index")
	require.NoError(err)
	require.Equal("true\n", out)

	out, err = execConfigCmd(t, c, "setup.psi-mem")
	require.NoError(err)
	require.Equal("12.5\n", out)

	out, err = execConfigCmd(t, c, "sync.branch")
	require.NoError(err)
	require.Equal("main=git_main-abfs\nother=git_other-abfs\n", out)

	// Unset string and unset/empty slice print nothing and exit 0
	cEmpty, _ := setupTestConfigCmd(t)
	out, err = execConfigCmd(t, cEmpty, "remote-servers")
	require.NoError(err)
	require.Empty(out)

	out, err = execConfigCmd(t, cEmpty, "remote-project")
	require.NoError(err)
	require.Empty(out)
}

func TestReadSpecificConfigKey_Flags(t *testing.T) {
	require := require.New(t)

	// --as-read (-r) vs --remote vs effective
	newCmdWithLayers := func() *configCmd {
		c, _ := setupTestConfigCmd(t)
		remoteServers := []string{"remote-override:443"}
		remoteProject := "remote-proj"
		localCache := "/local/cache"
		flagServers := []string{"flag-override:443"}

		c.Instance.RemoteConfig = &instance.ConfigOptional{
			RemoteServers: &remoteServers,
			RemoteProject: &remoteProject,
		}
		c.Instance.LocalConfig = &instance.ConfigOptional{
			CacheDir: &localCache,
		}
		c.Instance.FlagsConfig = &instance.ConfigOptional{
			RemoteServers: &flagServers,
		}

		// Effective config merges Default -> Remote -> Local -> Flags
		eff := c.Instance.DefaultConfig.Clone()
		eff.Apply(c.Instance.RemoteConfig)
		eff.Apply(c.Instance.LocalConfig)
		eff.Apply(c.Instance.FlagsConfig)
		c.Config = eff
		return c
	}

	// Effective config sees flag override for remote-servers and remote override for remote-project
	out, err := execConfigCmd(t, newCmdWithLayers(), "remote-servers")
	require.NoError(err)
	require.Equal("flag-override:443\n", out)

	out, err = execConfigCmd(t, newCmdWithLayers(), "remote-project")
	require.NoError(err)
	require.Equal("remote-proj\n", out)

	// --remote sees only RemoteConfig (and preserves explicit false/zero overrides across full, glob, and key modes)
	out, err = execConfigCmd(t, newCmdWithLayers(), "--remote", "remote-servers")
	require.NoError(err)
	require.Equal("remote-override:443\n", out)

	out, err = execConfigCmd(t, newCmdWithLayers(), "--remote", "cache-dir")
	require.NoError(err)
	require.Empty(out)

	newRemoteFalseCmd := func() *configCmd {
		c, _ := setupTestConfigCmd(t)
		remoteCC := false
		c.Instance.RemoteConfig = &instance.ConfigOptional{
			SetupRemoteCC: &remoteCC,
		}
		return c
	}
	out, err = execConfigCmd(t, newRemoteFalseCmd(), "--remote")
	require.NoError(err)
	require.Equal("setup.remote-cc: false\n", out)

	out, err = execConfigCmd(t, newRemoteFalseCmd(), "--remote", "setup.*")
	require.NoError(err)
	require.Equal("setup.remote-cc: false\n", out)

	out, err = execConfigCmd(t, newRemoteFalseCmd(), "--remote", "setup.remote-cc")
	require.NoError(err)
	require.Equal("false\n", out)

	// -r (--as-read) sees LocalConfig + FlagsConfig, not RemoteConfig or DefaultConfig
	out, err = execConfigCmd(t, newCmdWithLayers(), "-r", "remote-project")
	require.NoError(err)
	require.Empty(out)

	out, err = execConfigCmd(t, newCmdWithLayers(), "-r", "cache-dir")
	require.NoError(err)
	require.Equal("/local/cache\n", out)

	// -D (--no-defaults) omits values matching DefaultConfig, but keeps zero-value overrides
	cNoDef, _ := setupTestConfigCmd(t)
	out, err = execConfigCmd(t, cNoDef, "-D", "fs")
	require.NoError(err)
	require.Empty(out)

	cZeroOverride, _ := setupTestConfigCmd(t)
	cZeroOverride.Config.EnableIndex = false // DefaultConfig has true
	cZeroOverride.Config.MaxMounts = 0       // DefaultConfig has 10
	out, err = execConfigCmd(t, cZeroOverride, "-D", "enable-index")
	require.NoError(err)
	require.Equal("false\n", out)

	cZeroMounts, _ := setupTestConfigCmd(t)
	cZeroMounts.Config.MaxMounts = 0
	out, err = execConfigCmd(t, cZeroMounts, "-D", "max-mounts")
	require.NoError(err)
	require.Equal("0\n", out)

	// --watch with a single key filters output to that key
	cWatch, _ := setupTestConfigCmd(t)
	t.Cleanup(func() { _ = cWatch.Instance.Close() })
	cWatch.Config.RemoteServers = []string{"watch-server:443"}
	cWatch.watch = true
	cWatch.keys = []string{"remote-servers"}
	watchCtx, cancel := context.WithCancel(context.Background())
	cancel()

	oldStdout := os.Stdout
	r, w, pipeErr := os.Pipe()
	require.NoError(pipeErr)
	os.Stdout = w
	err = cWatch.run(watchCtx)
	_ = w.Close()
	os.Stdout = oldStdout
	watchBytes, readErr := io.ReadAll(r)
	_ = r.Close()
	require.NoError(readErr)
	require.ErrorIs(err, context.Canceled)
	watchOut := string(watchBytes)
	require.Contains(watchOut, "Current Config:\n  remote-servers:\n      - watch-server:443\n")
	require.NotContains(watchOut, "cache-dir:")
}

func TestReadSpecificConfigKey_Errors(t *testing.T) {
	require := require.New(t)

	// Unknown key
	c, _ := setupTestConfigCmd(t)
	_, err := execConfigCmd(t, c, "nonexistent-key")
	require.Error(err)
	require.Contains(err.Error(), `Invalid config key: "nonexistent-key"`)

	// Disallowed with --write and --edit for single exact key
	for _, flag := range []string{"-w", "-e"} {
		cFlag, _ := setupTestConfigCmd(t)
		_, err = execConfigCmd(t, cFlag, flag, "remote-servers")
		require.Error(err)
		require.Contains(err.Error(), "Cannot specify config keys with --write or --edit")
	}
}

func TestReadSpecificConfigKey_AllFieldsSupported(t *testing.T) {
	require := require.New(t)

	typ := reflect.TypeFor[instance.Config]()
	for i := range typ.NumField() {
		yamlTag := typ.Field(i).Tag.Get("yaml")
		key := strings.Split(yamlTag, ",")[0]
		require.NotEmpty(key)

		c, _ := setupTestConfigCmd(t)
		_, err := execConfigCmd(t, c, key)
		require.NoError(err, "effective lookup failed for key %q", key)

		cRead, _ := setupTestConfigCmd(t)
		_, err = execConfigCmd(t, cRead, "-r", key)
		require.NoError(err, "--as-read lookup failed for key %q", key)
	}
}

func TestReadConfigWildcard(t *testing.T) {
	require := require.New(t)

	c, _ := setupTestConfigCmd(t)
	c.Config.RemoteServers = []string{"abfs-1:443", "abfs-2:443"}
	c.Config.RemoteProject = "my-gcp-proj"
	c.Config.CacheDir = "/custom/cache"

	// Prefix glob outputs filtered YAML only for matching keys
	out, err := execConfigCmd(t, c, "remote-*")
	require.NoError(err)
	require.Contains(out, "remote-servers:\n    - abfs-1:443\n    - abfs-2:443\n")
	require.Contains(out, "remote-project: my-gcp-proj\n")
	require.NotContains(out, "cache-dir:")

	// '?' single-character glob (matches setup.psi-mem, not setup.psi-io)
	cPSI, _ := setupTestConfigCmd(t)
	cPSI.Config.SetupPSIIO = 5
	cPSI.Config.SetupPSIMem = 15
	out, err = execConfigCmd(t, cPSI, "setup.psi-???")
	require.NoError(err)
	require.Equal("setup.psi-mem: 15\n", out)

	// Valid pattern where all matching keys are unset prints nothing and exits 0
	cEmpty, _ := setupTestConfigCmd(t)
	out, err = execConfigCmd(t, cEmpty, "rbe-*")
	require.NoError(err)
	require.Empty(out)

	// Wildcard with -r (--as-read) and -D (--no-defaults)
	cLocal, _ := setupTestConfigCmd(t)
	localCC := false
	localCache := "/local/cache"
	cLocal.Instance.LocalConfig = &instance.ConfigOptional{
		SetupRemoteCC: &localCC,
		CacheDir:      &localCache,
	}
	out, err = execConfigCmd(t, cLocal, "-r", "setup.*")
	require.NoError(err)
	require.Equal("setup.remote-cc: false\n", out)

	cNoDef, _ := setupTestConfigCmd(t)
	cNoDef.Config.SetupPSIMem = 42 // overrides default 10; other setup.* stay default
	out, err = execConfigCmd(t, cNoDef, "-D", "setup.*")
	require.NoError(err)
	require.Equal("setup.psi-mem: 42\n", out)

	// Pattern matching 0 schema keys errors (catches typos)
	cNoMatch, _ := setupTestConfigCmd(t)
	_, err = execConfigCmd(t, cNoMatch, "setpu.*")
	require.Error(err)
	require.Contains(err.Error(), `No config keys match "setpu.*"`)

	// Malformed glob syntax errors
	cBadGlob, _ := setupTestConfigCmd(t)
	_, err = execConfigCmd(t, cBadGlob, "setup.[")
	require.Error(err)
	require.Contains(err.Error(), `Invalid key pattern "setup.["`)

	// Disallowed with --write and --edit
	for _, flag := range []string{"-w", "-e"} {
		cFlag, _ := setupTestConfigCmd(t)
		_, err = execConfigCmd(t, cFlag, flag, "setup.*")
		require.Error(err)
		require.Contains(err.Error(), "Cannot specify config keys with --write or --edit")
	}
}

func TestReadConfigMultipleKeys(t *testing.T) {
	require := require.New(t)

	// Multiple exact keys output filtered YAML
	c, _ := setupTestConfigCmd(t)
	c.Config.RemoteServers = []string{"abfs-1:443", "abfs-2:443"}
	c.Config.CacheDir = "/custom/cache"
	c.Config.LogDir = "/custom/logs"

	out, err := execConfigCmd(t, c, "remote-servers", "cache-dir")
	require.NoError(err)
	require.Equal("remote-servers:\n    - abfs-1:443\n    - abfs-2:443\ncache-dir: /custom/cache\n", out)

	// Mixed exact key and wildcard pattern
	cMixed, _ := setupTestConfigCmd(t)
	cMixed.Config.CacheDir = "/custom/cache"
	cMixed.Config.SetupPSIMem = 15
	out, err = execConfigCmd(t, cMixed, "cache-dir", "setup.psi-*")
	require.NoError(err)
	require.Equal("cache-dir: /custom/cache\nsetup.psi-mem: 15\n", out)

	// Multiple wildcard patterns
	cMultiGlob, _ := setupTestConfigCmd(t)
	cMultiGlob.Config.RemoteProject = "proj-1"
	cMultiGlob.Config.RBEInstance = "rbe-inst-1"
	out, err = execConfigCmd(t, cMultiGlob, "remote-*", "rbe-*")
	require.NoError(err)
	require.Contains(out, "remote-project: proj-1\n")
	require.Contains(out, "rbe-instance: rbe-inst-1\n")
	require.NotContains(out, "cache-dir:")

	// Each argument is validated individually (catches typos alongside valid keys)
	cBadKey, _ := setupTestConfigCmd(t)
	_, err = execConfigCmd(t, cBadKey, "cache-dir", "bogus-key")
	require.Error(err)
	require.Contains(err.Error(), `Invalid config key: "bogus-key"`)

	cBadGlob, _ := setupTestConfigCmd(t)
	_, err = execConfigCmd(t, cBadGlob, "remote-*", "setpu.*")
	require.Error(err)
	require.Contains(err.Error(), `No config keys match "setpu.*"`)
}
