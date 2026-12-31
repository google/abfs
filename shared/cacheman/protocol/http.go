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

package protocol

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/abfs/shared/entities"
)

type WaitResult struct {
	Idle    bool  `json:"Idle"`
	Blocked int64 `json:"Blocked"`
	Failed  int64 `json:"Failed"`
}

func (r WaitResult) Err() error {
	return r.Check(false, false)
}

func (r WaitResult) Check(ignoreBlocked, ignoreFailed bool) error {
	if !r.Idle {
		return errors.New("timeout waiting for dagsync to be idle")
	}
	if (!ignoreFailed && r.Failed > 0) || (!ignoreBlocked && r.Blocked > 0) {
		return fmt.Errorf("dagsync is idle but there are %d failed and %d blocked nodes", r.Failed, r.Blocked)
	}
	return nil
}

type GetRefsReq struct {
	Server  string
	Project string
	Refs    []string
}

type RefHash struct {
	Ref  string
	Hash string
}

type RefXchg struct {
	Ref     string
	Current string
	Desired string
}

type PutRefsReq struct {
	Server   string
	Project  string
	Refs     []RefHash
	Blocking bool
}

type XchgRefReq struct {
	Server   string
	Project  string
	Ref      string
	Current  string
	Desired  string
	Blocking bool
}

type XchgRefsReq struct {
	Server   string
	Project  string
	Refs     []RefXchg
	Blocking bool
}

type SearchRefsReq struct {
	Server    string
	Project   string
	RefPrefix string
	Limit     int
}

type ProjectRefHash struct {
	Project string
	Ref     string
	Hash    string
}

type CleanReq struct {
	Blobs   bool
	Objects bool
	Aris    bool
	Hashes  []string
}

type NewMapMessage struct {
	From      entities.Hash
	To        entities.Hash
	LocalOnly bool
}

type ExecuteRequest struct {
	EvalRequest    entities.Hash
	Patches        []entities.Hash
	StoreMapResult bool
	PrefetchInputs bool
}

type WaitForRequest struct {
	TimeoutSecs float64 // Zero means no timeout.
	Priority    float64
	Objects     []entities.Hash
}

type IdentityPutReq struct {
	SHA1   entities.Hash
	SHA256 string
	Size   int64
	Type   int // 0: File, 1: Symlink, 2: Directory
}

type IdentityGetReq struct {
	SHA1 entities.Hash
}

type IdentityGetResp struct {
	Found  bool
	SHA256 string
	Size   int64
	Type   int // 0: File, 1: Symlink, 2: Directory
}

type PrefetchRequest struct {
	Blobs    []entities.Hash
	Objects  []entities.Hash
	Priority float64
}

type KeepAliveManyReq struct {
	LeaseID uint64          `json:",omitempty"`
	Hashes  []entities.Hash `json:",omitempty"`
}

type ScanLeaseReq struct {
	LeaseID   uint64 `json:",omitempty"`
	MountID   string `json:",omitempty"`
	ScanError string `json:",omitempty"`
	Canceled  bool   `json:",omitempty"`
}

type ScanLeaseResp struct {
	LeaseID uint64 `json:",omitempty"`
}

type PushBuildMetricsReq struct {
	AndroidTarget     string
	BuildGoal         string
	Status            string
	BuildDurationSecs float64
	HasNinjaRun       bool
	CacheHitRatio     float64
	CacheHitCount     uint32
	CacheMissCount    uint32
	Phases            map[string]float64
}

type HTTP interface {
	GetRefs(ctx context.Context, server string, project string, refs []string) ([]entities.Hash, error)
	PutRefs(ctx context.Context, server string, project string, refs []entities.RefHash, blocking bool) error
	XchgRef(ctx context.Context, server string, project string, ref string, desired entities.Hash, current entities.Hash, blocking bool) error
	XchgRefs(ctx context.Context, server string, project string, refs []entities.RefXchg, blocking bool) error
	SearchRefs(ctx context.Context, server string, project string, refPrefix string, limit int) ([]entities.ProjectRefHash, error)
	UseMany(hashes []entities.Hash) error
	WaitIdle(timeout time.Duration) (WaitResult, error)
	Clean(req CleanReq) error
	SendNewMap(from, to entities.Hash, localOnly bool) error
	FetchMapRequest(key entities.Hash) error
	MapResults(from entities.Hash) ([]entities.Hash, error)
	DeepTree(ctx context.Context, tree entities.Hash) (entities.Hash, error)
	Execute(req entities.Hash, patches []entities.Hash, storeMapResult, PrefetchInputs bool) (resp entities.Hash, err error)
	WaitFor(timeout time.Duration, priority float64, objects []entities.Hash) (err error)
	Stats() (CacheManStats, error)
	KeepAlive(key entities.Hash) error
	KeepAliveMany(leaseID uint64, keys []entities.Hash) error
	AcquireScanLeaseForMount(ctx context.Context, mountID string) (uint64, error)
	ReleaseScanLeaseWithError(leaseID uint64, scanErr error) error
	UnregisterScanMount(mountID string) error
	IsObjectLocalOnly(key entities.Hash) (bool, error)
	StartGC() error
	Prefetch(blobs, objects []entities.Hash, priority float64) error
	PushBuildMetrics(req *PushBuildMetricsReq) error
}
