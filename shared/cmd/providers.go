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

package cmd

import (
	"errors"

	"github.com/google/abfs/binding"
	cachemanclient "github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/grpc/client"
	"github.com/google/abfs/store"
)

type Provider interface {
	Close() error
}

type InstanceResolver interface {
	ResolveInstance() *instance.Instance
}

type ConfigProvider struct {
	Instance *instance.Instance
	Config   *instance.Config
}

func newConfigProvider(c *CliExec) (*ConfigProvider, error) {
	if c.configProvider != nil {
		return c.configProvider, nil
	}
	inst := c.abfsCmd.(InstanceResolver).ResolveInstance()
	c.configProvider = &ConfigProvider{
		Instance: inst,
		Config:   inst.Config,
	}
	c.providers = append(c.providers, c.configProvider)
	return c.configProvider, nil
}

func (p *ConfigProvider) Close() error {
	return nil
}

type StoreProvider struct {
	config *ConfigProvider
	Store  entities.CASStore
}

func newStoreProvider(c *CliExec) (*StoreProvider, error) {
	if c.storeProvider != nil {
		return c.storeProvider, nil
	}
	configProvider, err := newConfigProvider(c)
	if err != nil {
		return nil, err
	}

	var s entities.CASStore
	if !configProvider.Config.NoLocalCache {
		s, err = store.NewCASStore(configProvider.Config.CacheDir, configProvider.Config.LocalOnly, configProvider.Config.FetchTimeout)
		if err != nil {
			return nil, err
		}
	} else {
		cliProvider, err := c.newABFSClientProvider()
		if err != nil {
			return nil, err
		}
		s = remote.NewRemoteStore(cliProvider.ABFSClient)
	}

	c.storeProvider = &StoreProvider{
		config: configProvider,
		Store:  s,
	}
	c.providers = append(c.providers, c.storeProvider)
	return c.storeProvider, nil
}

func (p *StoreProvider) Close() error {
	return p.Store.Close()
}

type CachemanProvider struct {
	config   *ConfigProvider
	Cacheman *cachemanclient.Client
}

func newCachemanProvider(c *CliExec) (*CachemanProvider, error) {
	if c.cachemanProvider != nil {
		return c.cachemanProvider, nil
	}
	configProvider, err := newConfigProvider(c)
	if err != nil {
		return nil, err
	}

	c.cachemanProvider = &CachemanProvider{
		config:   configProvider,
		Cacheman: cachemanclient.NewClient(configProvider.Config.CacheDir, configProvider.Config.FetchTimeout),
	}

	c.providers = append(c.providers, c.cachemanProvider)
	return c.cachemanProvider, nil
}

func (p *CachemanProvider) Close() error {
	return p.Cacheman.Close()
}

type ABFSClientProvider struct {
	config     *ConfigProvider
	ABFSClient *client.ABFSClient
}

func newABFSClientProvider(c *CliExec) (*ABFSClientProvider, error) {
	if c.abfsClientProvider != nil {
		return c.abfsClientProvider, nil
	}
	configProvider, err := newConfigProvider(c)
	if err != nil {
		return nil, err
	}

	config := configProvider.Config
	servers := config.EffectiveRemoteServers()
	if len(servers) == 0 {
		return nil, errors.New("remote address is required")
	}
	client, err := client.NewABFSClient(&client.ABFSClientOpts{
		Servers:  servers,
		AuthInfo: config.GetAuthInfo(),
	})
	if err != nil {
		return nil, err
	}

	c.abfsClientProvider = &ABFSClientProvider{
		config:     configProvider,
		ABFSClient: client,
	}

	c.providers = append(c.providers, c.abfsClientProvider)
	return c.abfsClientProvider, nil
}

func (p *ABFSClientProvider) Close() error {
	return p.ABFSClient.Close()
}

type MountClientProvider struct {
	config *ConfigProvider
}

func newMountClientProvider(c *CliExec) (*MountClientProvider, error) {
	if c.mountClientProvider != nil {
		return c.mountClientProvider, nil
	}
	configProvider, err := newConfigProvider(c)
	if err != nil {
		return nil, err
	}
	provider := &MountClientProvider{config: configProvider}
	c.mountClientProvider = provider
	c.providers = append(c.providers, provider)
	return provider, nil
}

func (p *MountClientProvider) Client(mountPoint string) (*binding.Client, error) {
	return binding.NewClient(mountPoint, entities.ABFSSocketFileName, p.config.Config.CacheDir, p.config.Config.LocalOnly, p.config.Config.FetchTimeout)
}

func (p *MountClientProvider) Close() error {
	return nil
}
