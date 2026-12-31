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
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/user"
)

type Instance struct {
	Name       string
	Dir        string
	BaseDir    string
	Flavor     Flavor
	BinaryName string
	User       string

	// The absolute path to the specific configuration file being used for the current instance.
	ConfigFile           string
	RemoteConfigFile     string
	RemoteConfig         *ConfigOptional
	RemoteConfigChecksum string
	DefaultConfig        *Config
	Config               *Config
	FlagsConfig          *ConfigOptional
	LocalConfig          *ConfigOptional

	configChangeCallbacks []ConfigChangeCallback
	lock                  sync.RWMutex
	watcher               *fsnotify.Watcher
	watchDone             chan struct{}
}

type ConfigChangeCallback func(*Config)

func NewInstance(name, dir, baseDir, binaryName string, flagsConfig *ConfigOptional, flavor Flavor) *Instance {
	currentUser, err := user.CurrentUser()
	if err != nil {
		panic(err)
	}
	i := &Instance{
		Name:             name,
		Dir:              dir,
		BaseDir:          baseDir,
		BinaryName:       binaryName,
		User:             currentUser.Username,
		Flavor:           flavor,
		ConfigFile:       filepath.Join(dir, "config"),
		RemoteConfigFile: filepath.Join(dir, ".remote-config"),
		FlagsConfig:      flagsConfig,
		DefaultConfig:    DefaultConfig(dir),
		RemoteConfig:     new(ConfigOptional),
	}
	i.readLocalConfigFile()
	i.readRemoteConfigFile()
	i.setConfig()
	return i
}

func (i *Instance) WriteConfig() error {
	i.lock.Lock()
	defer i.lock.Unlock()
	return WriteConfig(i.ConfigFile, i.LocalConfig, false)
}

func (i *Instance) StartWatchingConfigFile() error {
	i.lock.Lock()
	defer i.lock.Unlock()
	if i.watcher != nil {
		return nil
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	if err := watcher.Add(path.Dir(i.ConfigFile)); err != nil {
		_ = watcher.Close()
		return fmt.Errorf("failed to watch config file %q: %w", i.ConfigFile, err)
	}

	done := make(chan struct{})
	i.watcher = watcher
	i.watchDone = done
	debounceDur := 100 * time.Millisecond

	go func() {
		defer close(done)
		setTimer := time.NewTimer(debounceDur)
		setTimer.Stop()
		defer setTimer.Stop()

		for {
			select {
			case event, ok := <-watcher.Events:
				if !ok {
					return
				}
				switch filepath.Base(event.Name) {
				case filepath.Base(i.ConfigFile):
					if event.Op&fsnotify.Write == fsnotify.Write || event.Op&fsnotify.Create == fsnotify.Create {
						i.readLocalConfigFile()
						setTimer.Reset(debounceDur)
					}
				case filepath.Base(i.RemoteConfigFile):
					if event.Op&fsnotify.Write == fsnotify.Write || event.Op&fsnotify.Create == fsnotify.Create {
						i.readRemoteConfigFile()
						setTimer.Reset(debounceDur)
					}
				}
			case <-setTimer.C:
				i.setConfig()
			case err, ok := <-watcher.Errors:
				if !ok {
					return
				}
				log.Println("error:", err)
			}
		}
	}()

	return nil
}

func (i *Instance) Close() error {
	i.lock.Lock()
	watcher := i.watcher
	done := i.watchDone
	i.watcher = nil
	i.watchDone = nil
	i.lock.Unlock()

	if watcher == nil {
		return nil
	}
	err := watcher.Close()
	<-done
	return err
}

func (i *Instance) readFileConfig(path string) *ConfigOptional {
	config, err := ReadConfig[*ConfigOptional](path)
	if entities.IsNotExist(err) {
		return &ConfigOptional{}
	} else if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to read config: %v\n", err)
		return &ConfigOptional{}
	}

	return config
}

func (i *Instance) NewRemoteConfig(remoteConfig *ConfigOptional) {
	stripped := remoteConfig.withoutLocalOnlyFields()
	i.lock.Lock()
	i.RemoteConfig = stripped
	i.RemoteConfigChecksum = ""
	config, callbacks := i.rebuildConfigLocked()
	i.lock.Unlock()

	for _, callback := range callbacks {
		callback(config)
	}
}

func (i *Instance) GetConfig() *Config {
	i.lock.RLock()
	defer i.lock.RUnlock()
	return i.Config
}

func (i *Instance) GetRemoteConfig() *ConfigOptional {
	i.lock.RLock()
	defer i.lock.RUnlock()
	return i.RemoteConfig
}

func (i *Instance) RegisterConfigChange(callback ConfigChangeCallback) {
	i.lock.Lock()
	defer i.lock.Unlock()
	i.configChangeCallbacks = append(i.configChangeCallbacks, callback)
}

func (i *Instance) rebuildConfigLocked() (*Config, []ConfigChangeCallback) {
	config := i.DefaultConfig.Clone()
	config.Apply(i.RemoteConfig.withoutLocalOnlyFields())
	config.Apply(i.LocalConfig)
	config.Apply(i.FlagsConfig)

	i.Config = config
	return config, slices.Clone(i.configChangeCallbacks)
}

func (i *Instance) setConfig() {
	i.lock.Lock()
	config, callbacks := i.rebuildConfigLocked()
	i.lock.Unlock()

	for _, callback := range callbacks {
		callback(config)
	}
}

func (i *Instance) readLocalConfigFile() {
	i.lock.Lock()
	defer i.lock.Unlock()
	i.LocalConfig = i.readFileConfig(i.ConfigFile)
}

func (i *Instance) readRemoteConfigFile() {
	i.lock.Lock()
	defer i.lock.Unlock()

	config := i.readFileConfig(i.RemoteConfigFile)
	config.stripLocalOnlyFields()
	checksum := config.Checksum()
	if i.RemoteConfigChecksum == checksum {
		return
	}

	i.RemoteConfig = config
	i.RemoteConfigChecksum = checksum
}

func (i *Instance) SetNewRemoteConfig(remoteConfig *ConfigOptional) {
	remoteConfig = remoteConfig.withoutLocalOnlyFields()
	checksum := remoteConfig.Checksum()

	i.lock.Lock()
	defer i.lock.Unlock()
	if i.RemoteConfigChecksum == checksum {
		return
	}

	if err := WriteConfig(i.RemoteConfigFile, remoteConfig, true); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to write remote config: %v\n", err)
		return
	}
	i.RemoteConfig = remoteConfig
	i.RemoteConfigChecksum = checksum
}
