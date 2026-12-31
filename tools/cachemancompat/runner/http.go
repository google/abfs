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

// Scenarios for the protocol.HTTP methods.

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	goversion "github.com/hashicorp/go-version"

	cachemanclient "github.com/google/abfs/shared/cacheman/client"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/store"
)

// pendingTimeout bounds the waits that must fail.
const pendingTimeout = 2 * time.Second

func init() {
	scenarios["wait-reports-a-pending-upload"] = waitPendingUpload
	scenarios["interface-version"] = interfaceVersion
}

// interfaceVersion checks the /interface-version answer that `abfs doctor` and
// doctor.PreflightCheck compare with the client's version constants: both versions must
// parse, or every mount refuses to start.
func interfaceVersion(_ context.Context, cacheDir string) error {
	implemented, required, err := cachemanclient.NewHTTPClient(cacheDir).InterfaceVersion()
	if err != nil {
		return fmt.Errorf("InterfaceVersion: %w", err)
	}
	for _, v := range []string{implemented, required} {
		if _, err := goversion.NewVersion(v); err != nil {
			return fmt.Errorf("InterfaceVersion = %q, %q: %w", implemented, required, err)
		}
	}
	return nil
}

// waitPendingUpload asks cacheman to upload an object that is not in the cache yet, which
// blocks its sync: WaitFor must time out and WaitIdle must report the blocked upload
// (71dfdb2b turned that /sync/wait answer from a 408 into a 200 with a WaitResult).
// Writing the object then unblocks the upload, so both waits must succeed and leave the
// sync clean for the other scenarios.
func waitPendingUpload(ctx context.Context, cacheDir string) (err error) {
	cl := cachemanclient.NewClient(cacheDir, time.Minute)
	defer func() { _ = cl.Close() }()
	st, err := store.NewCASStore(cacheDir, false, time.Minute)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	obj, encoded, err := newObject()
	if err != nil {
		return err
	}
	// Write the object on every return path too, so that a failed check does not leave
	// the sync blocked and fail the later scenarios and CLI commands as well.
	written := false
	defer func() {
		if written {
			return
		}
		if putErr := st.PutObject(ctx, obj.Hash, encoded); putErr != nil {
			err = errors.Join(err, fmt.Errorf("writing the blocked object: %w", putErr))
		}
	}()
	hashes := []entities.Hash{obj.Hash}
	if err := wantTimeout(cl.WaitFor(pendingTimeout, 1.0, hashes)); err != nil {
		return fmt.Errorf("WaitFor an object missing from the cache: %w", err)
	}
	if err := wantSyncBlocked(cl, pendingTimeout); err != nil {
		return fmt.Errorf("WaitIdle while an upload is blocked on an object missing from the cache: %w", err)
	}
	if err := st.PutObject(ctx, obj.Hash, encoded); err != nil {
		return fmt.Errorf("PutObject: %w", err)
	}
	written = true
	if err := cl.WaitFor(time.Minute, 1.0, hashes); err != nil {
		return fmt.Errorf("WaitFor after writing the object: %w", err)
	}
	if err := waitIdle(cl, time.Minute); err != nil {
		return fmt.Errorf("WaitIdle after the upload: %w", err)
	}
	return nil
}

// wantTimeout returns nil iff err is the client's error for a 408 Request Timeout answer.
// The client has no typed error for it; every release formats a non-200 answer as
// "failed <method> <path>: <code> <http.Response.Status> <message>".
func wantTimeout(err error) error {
	if err == nil {
		return errors.New("succeeded; want a 408 timeout")
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("%d %s", http.StatusRequestTimeout, http.StatusText(http.StatusRequestTimeout))) {
		return fmt.Errorf("got %w; want a 408 timeout", err)
	}
	return nil
}

// waitIdle returns nil iff cacheman reports its sync idle with no failed or blocked node.
func waitIdle(cl *cachemanclient.Client, timeout time.Duration) error {
	res, err := cl.WaitIdle(timeout)
	if err != nil {
		return fmt.Errorf("WaitIdle: %w", err)
	}
	return res.Err()
}

// wantSyncBlocked returns nil iff WaitIdle answers with a WaitResult that reports the sync
// as not idle or with a blocked node; a transport or decoding error is not that answer.
func wantSyncBlocked(cl *cachemanclient.Client, timeout time.Duration) error {
	res, err := cl.WaitIdle(timeout)
	if err != nil {
		return fmt.Errorf("got error %w; want a WaitResult reporting the blocked upload", err)
	}
	if res.Idle && res.Blocked == 0 {
		return errors.New("reported an idle sync without blocked nodes")
	}
	return nil
}
