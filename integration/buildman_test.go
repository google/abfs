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

package integration

import (
	"context"
	"fmt"
	"log"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/binding"
	"github.com/google/abfs/buildman/builder"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/user"
	"github.com/google/abfs/store"
)

func TestServeSuccessfulBuild(t *testing.T) {
	// TODO: we should populate the test cache with data from a single fake project then make a small manifest referencing this project so we could do a fast mount and test here
	t.Skip("This test assumes that the local cache has the git commits from the pinned manifest in the cache. It also takes around 60s which is too long for a unit test.")
	b := GetBuilder(t, "android.googlesource.com")
	err := b.Serve(context.Background())
	require.NoError(t, err, "error from serving")
}

func GetBuilder(t *testing.T, gitServer string) *builder.BuildManBuilder {
	s, err := store.NewCASStore(cacheDir, true, 2*time.Second)
	if err != nil {
		t.Fatalf("failed to create CAS store at path %q: %v", cacheDir, err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Fatalf("error closing CAS store: %v", err)
		}
	})

	r, err := NewFakeReceiver(context.Background(), gitServer, s)
	if err != nil {
		t.Fatalf("failed to create fake receiver for git server %q: %v", gitServer, err)
	}

	return &builder.BuildManBuilder{
		ABFSBin:         abfsBin.bin,
		AbfsFlags:       []string{"--cache-dir", cacheDir},
		Receiver:        r,
		Store:           s,
		SkipHealthCheck: true,
	}
}

type fakeReceiver struct {
	h entities.Hash
}

var _ builder.Receiver = (*fakeReceiver)(nil)

func NewFakeReceiver(ctx context.Context, gitServer string, s *store.CASStore) (*fakeReceiver, error) {
	log.Printf("FakeBuildRequestProvider starting up for %q", gitServer)
	currUser, err := user.CurrentUser()
	if err != nil {
		return nil, err
	}

	hostname, err := os.Hostname()
	if err != nil {
		return nil, err
	}

	now := time.Now()
	reqCtx := binding.BuildRequestCtx{
		UserName:         currUser.Username,
		HostName:         hostname,
		RequestTime:      now,
		RequestTimestamp: now.UnixNano(),
	}
	var req *binding.BuildRequest
	switch gitServer {
	case "android.googlesource.com":
		req = &binding.BuildRequest{
			Version:            binding.CurrentBuildRequestVersion,
			RequestCtx:         reqCtx,
			PinnedManifestHash: entities.ZeroHash, // TODO
			BuildCommand:       "source build/envsetup.sh && lunch aosp_cf_x86_64_phone-trunk_staging-eng && m nothing",
		}
	default:
		return nil, fmt.Errorf("unknown git server %q given to fake build request provider", gitServer)
	}

	encoded, err := req.EncodeBytes()
	if err != nil {
		return nil, err
	}

	if err := s.PutObject(ctx, req.Hash, encoded); err != nil {
		return nil, err
	}

	return &fakeReceiver{
		h: req.Hash,
	}, nil
}

func (p *fakeReceiver) Receive(ctx context.Context, f func(context.Context, entities.Hash) error) error {
	return f(ctx, p.h)
}
