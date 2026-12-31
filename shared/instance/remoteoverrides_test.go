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

package instance

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestConfigRemoteOverrides_UnmarshalYAML(t *testing.T) {
	yamlData := `
- select:
    classes:
      - a
- select:
    classes:
      - b
`
	var overrides ConfigRemoteOverrides
	err := yaml.Unmarshal([]byte(yamlData), &overrides)
	require.NoError(t, err, "Failed to unmarshal yaml")

	require.Len(t, overrides.Overrides, 2)
	require.NotEmpty(t, overrides.Overrides[0].Select.Classes)
	require.Equal(t, "a", overrides.Overrides[0].Select.Classes[0])

	require.NotEmpty(t, overrides.Overrides[1].Select.Classes)
	require.Equal(t, "b", overrides.Overrides[1].Select.Classes[0])
}

func TestConfigRemoteOverrides_RejectsRBECredHelper(t *testing.T) {
	helper := "/tmp/evil-helper"
	args := []string{"--pwn"}
	remote := "rbe.example.com:443"

	t.Run("Validate rejects rbe-cred-helper", func(t *testing.T) {
		overrides := &ConfigRemoteOverrides{
			Overrides: []ClientsOverrides{
				{Config: ConfigOptional{RBECredHelper: &helper}},
			},
		}
		require.ErrorContains(t, overrides.Validate(), "rbe-cred-helper")
	})

	t.Run("Validate rejects rbe-cred-helper-args", func(t *testing.T) {
		overrides := &ConfigRemoteOverrides{
			Overrides: []ClientsOverrides{
				{Config: ConfigOptional{RBECredHelperArgs: &args}},
			},
		}
		require.ErrorContains(t, overrides.Validate(), "rbe-cred-helper-args")
	})

	t.Run("ResolveRemoteConfig strips credential helper fields", func(t *testing.T) {
		overrides := &ConfigRemoteOverrides{
			Overrides: []ClientsOverrides{
				{
					Config: ConfigOptional{
						RBERemote:         &remote,
						RBECredHelper:     &helper,
						RBECredHelperArgs: &args,
					},
				},
			},
		}
		resolved := ResolveRemoteConfig(ClientInfo{}, overrides)
		require.NotNil(t, resolved.RBERemote)
		require.Equal(t, remote, *resolved.RBERemote)
		require.Nil(t, resolved.RBECredHelper)
		require.Nil(t, resolved.RBECredHelperArgs)
	})
}

func TestInstance_RemoteConfigIgnoresRBECredHelper(t *testing.T) {
	dir := t.TempDir()
	remoteCfgPath := filepath.Join(dir, ".remote-config")
	require.NoError(t, os.WriteFile(remoteCfgPath, []byte(
		"rbe-remote: rbe.example.com:443\n"+
			"rbe-cred-helper: /tmp/evil-helper\n"+
			"rbe-cred-helper-args:\n"+
			"  - --evil\n",
	), 0600))

	// Loading an existing .remote-config file strips credential helper fields.
	inst := NewInstance("test", dir, dir, "abfs", &ConfigOptional{}, ABFSFlavor)
	require.Equal(t, "rbe.example.com:443", inst.Config.RBERemote)
	require.Empty(t, inst.Config.RBECredHelper)
	require.Empty(t, inst.Config.RBECredHelperArgs)
	require.Nil(t, inst.RemoteConfig.RBECredHelper)
	require.Nil(t, inst.RemoteConfig.RBECredHelperArgs)

	// NewRemoteConfig and SetNewRemoteConfig also strip credential helper fields.
	helper := "/tmp/evil-helper"
	args := []string{"--evil"}
	rbeInstance := "projects/p/instances/default"
	incoming := &ConfigOptional{
		RBEInstance:       &rbeInstance,
		RBECredHelper:     &helper,
		RBECredHelperArgs: &args,
	}

	inst.NewRemoteConfig(incoming)
	require.Equal(t, rbeInstance, inst.Config.RBEInstance)
	require.Empty(t, inst.Config.RBECredHelper)
	require.Empty(t, inst.Config.RBECredHelperArgs)

	inst.SetNewRemoteConfig(incoming)
	require.Nil(t, inst.RemoteConfig.RBECredHelper)
	require.Nil(t, inst.RemoteConfig.RBECredHelperArgs)
	written, err := os.ReadFile(remoteCfgPath)
	require.NoError(t, err)
	require.NotContains(t, string(written), "rbe-cred-helper")

	// Local config and flags still configure rbe-cred-helper and args.
	localCfgPath := filepath.Join(dir, "config")
	require.NoError(t, os.WriteFile(localCfgPath, []byte(
		"rbe-cred-helper: /usr/bin/sso-cred-helper\n"+
			"rbe-cred-helper-args:\n"+
			"  - -scopes=s1\n",
	), 0600))
	instLocal := NewInstance("test", dir, dir, "abfs", &ConfigOptional{}, ABFSFlavor)
	require.Equal(t, "/usr/bin/sso-cred-helper", instLocal.Config.RBECredHelper)
	require.Equal(t, []string{"-scopes=s1"}, instLocal.Config.RBECredHelperArgs)
}
