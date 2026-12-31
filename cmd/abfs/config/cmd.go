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
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/google/abfs/editor"
	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/clierr"
	"github.com/google/abfs/shared/cmd/root"
	"github.com/google/abfs/shared/instance"
)

type configCmd struct {
	*root.RootCmd
	*cmd.ConfigProvider
	keys       []string
	keepFields map[string]bool
	asRead     bool
	remote     bool
	write      bool
	edit       bool
	noDefaults bool
	watch      bool
}

func NewCmd(rootCmd *root.RootCmd) *configCmd {
	return &configCmd{RootCmd: rootCmd}
}

func (c *configCmd) Spec() cmd.CmdSpec {
	return cmd.CmdSpec{
		Name:  "config",
		Usage: "([-r] | [-w] | [-e] | [--watch] | [--remote]) [-D] [<key>...]",
		Desc:  `Show the effective config (or matching config key(s), supporting * ? [] globs) or optionally write/edit the config file`,
	}
}

func (c *configCmd) RegisterFlags(fl *pflag.FlagSet) {
	fl.BoolVarP(&c.asRead, "as-read", "r", false, "Print config as read from config file")
	fl.BoolVarP(&c.write, "write", "w", false, "Write config to the specified config file")
	fl.BoolVarP(&c.edit, "edit", "e", false, "Edit the config file")
	fl.BoolVarP(&c.remote, "remote", "", false, "Print remote config overrides")
	fl.BoolVarP(&c.watch, "watch", "", false, "Watch for changes in the config file and print the effective config")
	fl.BoolVarP(&c.noDefaults, "no-defaults", "D", false, "Don't show/write the config entries with default values")
}

func (c *configCmd) localConfig() *instance.ConfigOptional {
	config := c.Instance.LocalConfig.Clone()
	config.Apply(c.Instance.FlagsConfig)
	if !c.noDefaults {
		return config
	}
	var newConfig = *config
	newConfig.RemoveUnchanged(c.Instance.DefaultConfig)
	return &newConfig
}

func (c *configCmd) remoteConfig() *instance.ConfigOptional {
	config := c.Instance.GetRemoteConfig().Clone()
	if c.noDefaults {
		config.RemoveUnchanged(c.Instance.DefaultConfig)
	}
	return config
}

// plainKeyMode reports whether a single exact key should be printed as raw
// plain text (for scripting) rather than YAML.
func (c *configCmd) plainKeyMode() bool {
	return len(c.keys) == 1 && !c.watch && !isWildcard(c.keys[0])
}

func (c *configCmd) printConfig(config *instance.Config, prefix string) {
	co := config.NonZeroToOverride()
	if c.noDefaults {
		co.RemoveUnchanged(c.Instance.DefaultConfig)
	}
	filterOptional(co, c.keepFields)
	buf := bytes.NewBuffer(nil)
	if err := co.EncodeHuman(buf); err != nil {
		log.Fatalf("Failed to encode config: %v", err)
	}
	if buf.Len() == 0 {
		return
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(buf.String(), "\n"), "\n") {
		fmt.Println(prefix + line)
	}
}

func isWildcard(key string) bool {
	return strings.ContainsAny(key, "*?[")
}

func matchConfigFields(patterns []string) (map[string]bool, error) {
	tC := reflect.TypeFor[instance.Config]()
	matched := make([]int, len(patterns))
	keep := make(map[string]bool)
	for i := range tC.NumField() {
		field := tC.Field(i)
		tagKey, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
		if tagKey == "" || tagKey == "-" {
			continue
		}
		for j, pattern := range patterns {
			ok, err := path.Match(pattern, tagKey)
			if err != nil {
				return nil, clierr.CLIErr("Invalid key pattern %q: %v", pattern, err)
			}
			if ok {
				matched[j]++
				keep[field.Name] = true
			}
		}
	}
	for j, pattern := range patterns {
		if matched[j] == 0 {
			if isWildcard(pattern) {
				return nil, clierr.CLIErr("No config keys match %q", pattern)
			}
			return nil, clierr.CLIErr("Invalid config key: %q", pattern)
		}
	}
	return keep, nil
}

func filterOptional(co *instance.ConfigOptional, keep map[string]bool) {
	if len(keep) == 0 {
		return
	}
	vO := reflect.ValueOf(co).Elem()
	tO := vO.Type()
	for i := range vO.NumField() {
		if !keep[tO.Field(i).Name] {
			vO.Field(i).SetZero()
		}
	}
}

func lookupConfigField(key string) (reflect.StructField, bool) {
	t := reflect.TypeFor[instance.Config]()
	for i := range t.NumField() {
		field := t.Field(i)
		if tagKey, _, _ := strings.Cut(field.Tag.Get("yaml"), ","); tagKey != "" && tagKey != "-" && tagKey == key {
			return field, true
		}
	}
	return reflect.StructField{}, false
}

func formatValue(v reflect.Value) string {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return ""
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Slice:
		var lines []string
		for i := range v.Len() {
			lines = append(lines, fmt.Sprint(v.Index(i).Interface()))
		}
		return strings.Join(lines, "\n")
	case reflect.Map:
		var lines []string
		for _, k := range v.MapKeys() {
			lines = append(lines, fmt.Sprintf("%v=%v", k.Interface(), v.MapIndex(k).Interface()))
		}
		slices.Sort(lines)
		return strings.Join(lines, "\n")
	default:
		return fmt.Sprint(v.Interface())
	}
}

func (c *configCmd) readKey(key string) (string, error) {
	field, ok := lookupConfigField(key)
	if !ok {
		return "", clierr.CLIErr("Invalid config key: %q", key)
	}
	switch {
	case c.remote:
		return formatValue(reflect.ValueOf(c.remoteConfig()).Elem().FieldByName(field.Name)), nil
	case c.asRead:
		return formatValue(reflect.ValueOf(c.localConfig()).Elem().FieldByName(field.Name)), nil
	default:
		v := reflect.ValueOf(c.Config).Elem().FieldByIndex(field.Index)
		if c.noDefaults && reflect.DeepEqual(v.Interface(), reflect.ValueOf(c.Instance.DefaultConfig).Elem().FieldByIndex(field.Index).Interface()) {
			return "", nil
		}
		return formatValue(v), nil
	}
}

func (c *configCmd) Exec(ctx context.Context, fl *pflag.FlagSet) error {
	c.keys = fl.Args()

	opCount := 0
	for _, op := range []bool{c.watch, c.asRead, c.write, c.remote, c.edit} {
		if op {
			opCount++
		}
	}
	if opCount > 1 {
		return clierr.CLIErr("Only one of --watch, --as-read, --remote, --write, and --edit can be specified")
	}

	return c.run(ctx)
}

func (c *configCmd) run(ctx context.Context) error {
	c.keepFields = nil
	if len(c.keys) > 0 {
		if c.write || c.edit {
			return clierr.CLIErr("Cannot specify config keys with --write or --edit")
		}
		if c.plainKeyMode() {
			val, err := c.readKey(c.keys[0])
			if err != nil {
				return err
			}
			if val != "" {
				fmt.Println(val)
			}
			return nil
		}
		var err error
		c.keepFields, err = matchConfigFields(c.keys)
		if err != nil {
			return err
		}
	}

	switch {
	case c.watch:
		fmt.Printf("%s Current Config:\n", time.Now().Format("2006-01-02 15:04:05"))
		c.printConfig(c.Config, "  ")
		c.Instance.RegisterConfigChange(func(config *instance.Config) {
			fmt.Printf("\n%s Config updated:\n", time.Now().Format("2006-01-02 15:04:05"))
			c.printConfig(config, "  ")
		})
		if err := c.Instance.StartWatchingConfigFile(); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()

	case c.remote, c.asRead:
		config := c.localConfig()
		if c.remote {
			config = c.remoteConfig()
		}
		filterOptional(config, c.keepFields)
		if err := config.EncodeHuman(os.Stdout); err != nil {
			return fmt.Errorf("failed to encode config: %v", err)
		}

	case c.write:
		config := c.localConfig()
		if err := instance.WriteConfig(c.Instance.ConfigFile, config, false); err != nil {
			return fmt.Errorf("failed to write config: %v", err)
		}
		fmt.Printf("Wrote config to %q.\n", c.Instance.ConfigFile)

	case c.edit:
		return c.editConfig()

	default:
		c.printConfig(c.Config, "")
	}
	return nil
}

func (c *configCmd) editConfig() error {
	configFile := c.Instance.ConfigFile
	configDir := filepath.Dir(configFile)

	vimSpecs := editor.BuildStructVimSpecs[instance.Config]()

	err := editor.EditWithValidation(editor.EditOptions{
		TargetFile:    configFile,
		TempDir:       configDir,
		TempPrefix:    filepath.Base(configFile) + ".",
		FileExtension: ".yaml",
		RejectedFile:  configFile + ".rejected",
		Filetype:      "yaml",
		VimSpecs:      vimSpecs,
		Validate: func(tmpPath string) error {
			return validateEditedConfig(tmpPath, c.Instance)
		},
	})
	if err != nil {
		return err
	}

	fmt.Printf("Wrote config to %q.\n", configFile)
	return nil
}

func validateEditedConfig(tmpPath string, inst *instance.Instance) error {
	editedConfig, err := instance.ReadConfig[*instance.ConfigOptional](tmpPath)
	if err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}

	effectiveConfig := inst.DefaultConfig.Clone()
	effectiveConfig.Apply(inst.GetRemoteConfig())
	effectiveConfig.Apply(editedConfig)
	effectiveConfig.Apply(inst.FlagsConfig)
	if err := effectiveConfig.Validate(); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	return nil
}
