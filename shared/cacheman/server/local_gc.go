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

package server

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/google/abfs/shared/cacheman/protocol"
)

const (
	// Max time an active scan lease stays valid without a KeepAliveMany heartbeat.
	defaultScanLeaseTTL = 2 * time.Minute
	// Minimum elapsed time between automatic mark-and-sweep GC cycles.
	defaultLocalGCInterval = 15 * time.Minute
	// Grace window before an unresponsive or failing mount stops blocking sweep.
	defaultMountActiveTTL = 2 * defaultLocalGCInterval
)

type gcQueueItem struct {
	isSweep bool
	isTier1 bool
	mountID string
	// For non-sweep items: Used to communicate back to caller the leaseID once it is at
	// head of the queue.
	ch       chan uint64
	canceled bool
	// For sweep items: Communicate to waiters of a sweep event.
	doneChs []chan error
}

type mountScanState struct {
	lastCompletedScanStart time.Time
	lastCompletedScanEnd   time.Time
	activeScanStart        time.Time
	firstQueuedAt          time.Time
	// Last healthy activity (registration, heartbeat without failures, or clean scan completion);
	// bounds the grace window so a chronically failing mount cannot block sweep past mountActiveTTL.
	lastHealthy time.Time
	// Last coordinator contact of any kind (lease request, heartbeat, or release, including failed scans);
	// keeps failing mounts in c.mounts for error reporting, and prunes crashed mounts once no contact occurs for mountActiveTTL.
	lastContact time.Time
	// Number of pending lease requests currently waiting in the queue for this mount
	// (ensures at most one request per mount enters Tier 1 and prevents pruning while queued).
	queuedCount         int
	consecutiveFailures int
	lastScanError       string
	lastScanErrorTime   time.Time
}

// localGCCoordinator serializes mount keep-alive scans and local GC sweeps in a
// 3-tier priority queue (`[Tier 1: unscanned mounts] -> [Tier 2: SWEEP] -> [Tier 3: already-scanned mounts]`)
// so that:
//  1. Only one mount scans at a time (avoiding concurrent VFS/BadgerDB thrashing).
//  2. Out-of-band scan bursts triggered by `abfs repo sync`, `abfs ws attach`, or
//     snapshot restores on one mount cannot trigger Sweep before an idle mount's
//     15m timer fires, nor can they starve Sweep behind repeat scans.
//  3. Sweep caps its timestamp cutoff using safeWatermarkLocked() so slow multi-mount
//     scan rounds cannot prematurely sweep objects skipped by keepAliveCooldown.
type localGCCoordinator struct {
	mu             sync.Mutex
	nextLeaseID    uint64
	activeLeaseID  uint64
	activeMountID  string
	leaseTimer     *time.Timer
	leaseTTL       time.Duration
	gcInterval     time.Duration
	mountActiveTTL time.Duration
	cycleStartTime time.Time
	lastSweepTime  time.Time
	sweepRunning   bool
	sweepWaiters   []chan error
	sweepQueued    bool
	// Note that we use a simple queue and iteration for many operations; however, the queue
	// is expected be bounded to a small size because of limited active mounts.
	queue   []*gcQueueItem
	mounts  map[string]*mountScanState
	sweepFn func(cycleStart time.Time) error
}

func newLocalGCCoordinator(sweepFn func(cycleStart time.Time) error) *localGCCoordinator {
	return &localGCCoordinator{
		leaseTTL:       defaultScanLeaseTTL,
		gcInterval:     defaultLocalGCInterval,
		mountActiveTTL: defaultMountActiveTTL,
		lastSweepTime:  time.Now(),
		mounts:         make(map[string]*mountScanState),
		sweepFn:        sweepFn,
	}
}

func (c *localGCCoordinator) AcquireLeaseForMount(ctx context.Context, mountID string, closeChan <-chan struct{}) (uint64, error) {
	if mountID == "" {
		return 0, errors.New("mountID is required")
	}
	c.mu.Lock()
	now := time.Now()
	m := c.getOrCreateMountLocked(mountID, now)
	m.lastContact = now
	c.pruneStaleMountsLocked(now)

	if c.activeLeaseID == 0 && !c.sweepRunning && len(c.queue) == 0 {
		leaseID := c.grantLeaseLocked(mountID)
		c.mu.Unlock()
		return leaseID, nil
	}

	item := &gcQueueItem{ch: make(chan uint64, 1), mountID: mountID}
	m.queuedCount++
	if m.lastCompletedScanStart.IsZero() && m.firstQueuedAt.IsZero() {
		m.firstQueuedAt = now
	}
	if c.activeMountID != mountID && m.queuedCount == 1 && c.isMountWithinGraceLocked(m, now) && (m.lastCompletedScanEnd.IsZero() || m.lastCompletedScanEnd.Before(c.lastSweepTime)) {
		item.isTier1 = true
	}

	// Queue maintains a 3-tier order:
	//   [Tier 1: unscanned mounts in current cycle] -> [Tier 2: SWEEP] -> [Tier 3: already-scanned mounts]
	// This guarantees every active mount gets to mark before SWEEP executes, while preventing fast/chatty
	// mounts from either delaying unscanned mounts or starving SWEEP.
	inserted := false
	if item.isTier1 {
		for i, qItem := range c.queue {
			if qItem.isSweep || !qItem.isTier1 {
				c.queue = append(c.queue[:i], append([]*gcQueueItem{item}, c.queue[i:]...)...)
				inserted = true
				break
			}
		}
	}
	if !inserted {
		c.queue = append(c.queue, item)
	}
	c.mu.Unlock()

	select {
	case leaseID := <-item.ch:
		if leaseID == 0 {
			return 0, errors.New("mount unregistered")
		}
		return leaseID, nil
	case <-ctx.Done():
		c.cancelWaiter(item)
		return 0, ctx.Err()
	case <-closeChan:
		c.cancelWaiter(item)
		return 0, errors.New("cacheman stopped")
	}
}

func (c *localGCCoordinator) cancelWaiter(item *gcQueueItem) {
	_ = c.withLockAndAdvance(func() {
		item.canceled = true
		select {
		case leaseID := <-item.ch:
			if leaseID == 0 {
				return
			}
			// The lease was just handed to this waiter right as it canceled; release it.
			if c.activeLeaseID == leaseID {
				c.stopTimerLocked()
				c.activeLeaseID = 0
				c.activeMountID = ""
			}
			if m, ok := c.mounts[item.mountID]; ok {
				m.activeScanStart = time.Time{}
				if m.queuedCount == 0 && m.lastCompletedScanStart.IsZero() {
					delete(c.mounts, item.mountID)
				}
			}
		default:
			if m, ok := c.mounts[item.mountID]; ok {
				if m.queuedCount > 0 {
					m.queuedCount--
				}
				if m.queuedCount == 0 && m.lastCompletedScanStart.IsZero() && c.activeMountID != item.mountID {
					delete(c.mounts, item.mountID)
				}
			}
		}
	})
}

func (c *localGCCoordinator) RenewLease(leaseID uint64) {
	if leaseID == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeLeaseID == leaseID {
		if m, ok := c.mounts[c.activeMountID]; ok {
			now := time.Now()
			m.lastContact = now
			if m.consecutiveFailures == 0 {
				m.lastHealthy = now
			}
		}
		c.resetTimerLocked(leaseID)
	}
}

func (c *localGCCoordinator) CancelLease(leaseID uint64) error {
	return c.withLockAndAdvance(func() {
		if leaseID == 0 || c.activeLeaseID != leaseID {
			return
		}
		now := time.Now()
		c.stopTimerLocked()
		mountID := c.activeMountID
		c.activeLeaseID = 0
		c.activeMountID = ""
		if m, ok := c.mounts[mountID]; ok {
			m.activeScanStart = time.Time{}
			if m.queuedCount == 0 && m.lastCompletedScanStart.IsZero() {
				delete(c.mounts, mountID)
			}
		}
		c.pruneStaleMountsLocked(now)
	})
}

func (c *localGCCoordinator) ReleaseLeaseWithError(leaseID uint64, scanErr string) error {
	return c.withLockAndAdvance(func() {
		if leaseID == 0 || c.activeLeaseID != leaseID {
			return
		}
		now := time.Now()
		c.stopTimerLocked()
		mountID := c.activeMountID
		c.activeLeaseID = 0
		c.activeMountID = ""
		if m, ok := c.mounts[mountID]; ok {
			m.lastContact = now
			if scanErr == "" {
				if !m.activeScanStart.IsZero() {
					m.lastCompletedScanStart = m.activeScanStart
				}
				m.lastCompletedScanEnd = now
				m.lastHealthy = now
				m.consecutiveFailures = 0
				m.lastScanError = ""
				m.lastScanErrorTime = time.Time{}
			} else {
				m.consecutiveFailures++
				m.lastScanError = scanErr
				m.lastScanErrorTime = now
			}
			m.activeScanStart = time.Time{}
		}
		c.pruneStaleMountsLocked(now)
		c.enqueueSweepIfDueLocked()
	})
}

func (c *localGCCoordinator) UnregisterMount(mountID string) {
	if mountID == "" {
		return
	}
	_ = c.withLockAndAdvance(func() {
		delete(c.mounts, mountID)
		for _, item := range c.queue {
			if !item.isSweep && item.mountID == mountID && !item.canceled {
				item.canceled = true
				close(item.ch)
			}
		}
		if c.activeMountID == mountID {
			c.stopTimerLocked()
			c.activeLeaseID = 0
			c.activeMountID = ""
		}
		if c.activeLeaseID == 0 && !c.sweepRunning && len(c.mounts) > 0 {
			c.enqueueSweepIfDueLocked()
		}
	})
}

func (c *localGCCoordinator) TriggerSweep() error {
	doneCh := make(chan error, 1)
	_ = c.withLockAndAdvance(func() {
		c.pruneStaleMountsLocked(time.Now())
		if c.sweepRunning && !c.sweepQueued && len(c.queue) == 0 {
			c.sweepWaiters = append(c.sweepWaiters, doneCh)
			return
		}
		c.enqueueSweepLocked(doneCh)
	})
	return <-doneCh
}

// TriggerSweepIfDue runs a sweep only if no scan or sweep is active/queued,
// at least gcInterval has elapsed since the last sweep, and all active mounts
// have completed a scan in the current cycle.
func (c *localGCCoordinator) TriggerSweepIfDue() error {
	return c.withLockAndAdvance(func() {
		c.pruneStaleMountsLocked(time.Now())
		if c.activeLeaseID == 0 && !c.sweepRunning && len(c.queue) == 0 {
			c.enqueueSweepIfDueLocked()
		}
	})
}

func (c *localGCCoordinator) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopTimerLocked()
}

func (c *localGCCoordinator) getOrCreateMountLocked(mountID string, now time.Time) *mountScanState {
	m, ok := c.mounts[mountID]
	if !ok {
		m = &mountScanState{lastHealthy: now, lastContact: now}
		c.mounts[mountID] = m
	}
	return m
}

// Only "healthy" check-ins are considered.
func (c *localGCCoordinator) isMountWithinGraceLocked(m *mountScanState, now time.Time) bool {
	if c.mountActiveTTL <= 0 {
		return true
	}
	ref := m.lastHealthy
	if m.consecutiveFailures == 0 && m.lastContact.After(ref) {
		ref = m.lastContact
	}
	return now.Sub(ref) <= c.mountActiveTTL
}

func (c *localGCCoordinator) pruneStaleMountsLocked(now time.Time) {
	if c.mountActiveTTL <= 0 {
		return
	}
	for id, m := range c.mounts {
		lastContact := m.lastContact
		if lastContact.IsZero() {
			lastContact = m.lastHealthy
		}
		if c.activeMountID != id && m.queuedCount == 0 && now.Sub(lastContact) > c.mountActiveTTL {
			delete(c.mounts, id)
		}
	}
}

func (c *localGCCoordinator) MountScanStats() ([]protocol.MountScanStat, []protocol.MountScanIssue, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	c.pruneStaleMountsLocked(now)

	queuedState := make(map[string]protocol.MountScanState)
	for _, item := range c.queue {
		if item.canceled || item.isSweep {
			continue
		}
		if item.isTier1 {
			queuedState[item.mountID] = protocol.MountScanStateQueuedTier1
		} else if _, exists := queuedState[item.mountID]; !exists {
			queuedState[item.mountID] = protocol.MountScanStateQueuedTier3
		}
	}

	var scans []protocol.MountScanStat
	var issues []protocol.MountScanIssue
	for id, m := range c.mounts {
		state := protocol.MountScanStateIdle
		if c.activeLeaseID != 0 && c.activeMountID == id {
			state = protocol.MountScanStateScanning
		} else if qs, ok := queuedState[id]; ok {
			state = qs
		}
		scans = append(scans, protocol.MountScanStat{
			MountID:             id,
			State:               state,
			ActiveScanStart:     m.activeScanStart,
			LastScanStart:       m.lastCompletedScanStart,
			LastScanEnd:         m.lastCompletedScanEnd,
			ScannedInEpoch:      !m.lastCompletedScanEnd.IsZero() && !m.lastCompletedScanEnd.Before(c.lastSweepTime),
			WithinGrace:         c.isMountWithinGraceLocked(m, now),
			ConsecutiveFailures: m.consecutiveFailures,
			LastError:           m.lastScanError,
			LastErrorTime:       m.lastScanErrorTime,
		})
		if m.consecutiveFailures > 0 {
			issues = append(issues, protocol.MountScanIssue{
				MountID:             id,
				ConsecutiveFailures: m.consecutiveFailures,
				LastError:           m.lastScanError,
				LastErrorTime:       m.lastScanErrorTime,
			})
		}
	}
	sort.Slice(scans, func(i, j int) bool {
		return scans[i].MountID < scans[j].MountID
	})
	sort.Slice(issues, func(i, j int) bool {
		return issues[i].MountID < issues[j].MountID
	})
	return scans, issues, c.sweepQueued
}

func (c *localGCCoordinator) MountScanIssues() []protocol.MountScanIssue {
	_, issues, _ := c.MountScanStats()
	return issues
}

func (c *localGCCoordinator) allActiveMountsScannedOrQueuedLocked() bool {
	now := time.Now()
	for id, m := range c.mounts {
		if !c.isMountWithinGraceLocked(m, now) {
			continue
		}
		if c.activeMountID == id || m.queuedCount > 0 {
			continue
		}
		if m.lastCompletedScanEnd.Before(c.lastSweepTime) {
			return false
		}
	}
	return true
}

// safeWatermarkLocked returns the earliest scan-start timestamp across the current
// GC cycle and all active mounts within their grace window.
//
// Why `cutoff = now - localGCThreshold (1h)` alone is not sufficient:
// BadgerIndexStore.KeepAliveMany skips DB writes for entries touched within
// keepAliveCooldown (10m), so a live object visited at scanStart can retain
// LastAliveTime = scanStart - 10m (leaving 50m of effective TTL before the 1h
// threshold). Because mount scans are serialized and scanning 2-3 full Android
// mounts + out/ under build load can exceed 50m, runLocalGCSweep caps cutoff at
// `safeWatermark - keepAliveCooldown` so objects referenced by any active mount in
// the current round are never swept.
func (c *localGCCoordinator) safeWatermarkLocked() time.Time {
	now := time.Now()
	watermark := c.cycleStartTime
	for _, m := range c.mounts {
		if !c.isMountWithinGraceLocked(m, now) {
			continue
		}
		var mountMark time.Time
		if !m.lastCompletedScanStart.IsZero() {
			mountMark = m.lastCompletedScanStart
		} else if !m.activeScanStart.IsZero() {
			mountMark = m.activeScanStart
		} else if !m.firstQueuedAt.IsZero() {
			mountMark = m.firstQueuedAt
		}
		if !mountMark.IsZero() && (watermark.IsZero() || mountMark.Before(watermark)) {
			watermark = mountMark
		}
	}
	return watermark
}

func (c *localGCCoordinator) grantLeaseLocked(mountID string) uint64 {
	now := time.Now()
	c.nextLeaseID++
	leaseID := c.nextLeaseID
	c.activeLeaseID = leaseID
	c.activeMountID = mountID
	if c.cycleStartTime.IsZero() {
		c.cycleStartTime = now
	}
	m := c.getOrCreateMountLocked(mountID, now)
	m.activeScanStart = now
	m.lastContact = now
	c.resetTimerLocked(leaseID)
	return leaseID
}

func (c *localGCCoordinator) resetTimerLocked(leaseID uint64) {
	c.stopTimerLocked()
	c.leaseTimer = time.AfterFunc(c.leaseTTL, func() {
		c.onLeaseExpired(leaseID)
	})
}

func (c *localGCCoordinator) stopTimerLocked() {
	if c.leaseTimer != nil {
		c.leaseTimer.Stop()
		c.leaseTimer = nil
	}
}

func (c *localGCCoordinator) onLeaseExpired(leaseID uint64) {
	_ = c.withLockAndAdvance(func() {
		if c.activeLeaseID != leaseID {
			return
		}
		mountID := c.activeMountID
		c.activeLeaseID = 0
		c.activeMountID = ""
		c.leaseTimer = nil
		// If a mount wedged past leaseTTL without heartbeating and has no other queued requests,
		// remove it from active mounts so a hung mount cannot stall GC.
		if m, ok := c.mounts[mountID]; ok {
			m.activeScanStart = time.Time{}
			if m.queuedCount == 0 {
				delete(c.mounts, mountID)
			}
		}
		c.pruneStaleMountsLocked(time.Now())
		c.enqueueSweepIfDueLocked()
	})
}

func (c *localGCCoordinator) withLockAndAdvance(fn func()) error {
	c.mu.Lock()
	fn()
	runSweep, cycleStart := c.dequeueNextLocked()
	c.mu.Unlock()
	if runSweep {
		return c.runSweep(cycleStart)
	}
	return nil
}

func (c *localGCCoordinator) enqueueSweepIfDueLocked() {
	if !c.sweepQueued && !c.sweepRunning && time.Since(c.lastSweepTime) >= c.gcInterval && c.allActiveMountsScannedOrQueuedLocked() {
		c.enqueueSweepLocked(nil)
	}
}

func (c *localGCCoordinator) enqueueSweepLocked(doneCh chan error) {
	if c.sweepQueued {
		if doneCh != nil {
			for i := len(c.queue) - 1; i >= 0; i-- {
				if c.queue[i].isSweep {
					c.queue[i].doneChs = append(c.queue[i].doneChs, doneCh)
					return
				}
			}
		}
		return
	}
	item := &gcQueueItem{isSweep: true}
	if doneCh != nil {
		item.doneChs = []chan error{doneCh}
	}
	c.sweepQueued = true
	// Place SWEEP (Tier 2) after all Tier 1 (unscanned) mounts and before all Tier 3 (already-scanned) mounts.
	for i, qItem := range c.queue {
		if !qItem.isTier1 {
			c.queue = append(c.queue[:i], append([]*gcQueueItem{item}, c.queue[i:]...)...)
			return
		}
	}
	c.queue = append(c.queue, item)
}

func (c *localGCCoordinator) dequeueNextLocked() (bool, time.Time) {
	for c.activeLeaseID == 0 && !c.sweepRunning && len(c.queue) > 0 {
		head := c.queue[0]
		c.queue = c.queue[1:]
		if head.canceled {
			continue
		}
		if !head.isSweep {
			if m, ok := c.mounts[head.mountID]; ok && m.queuedCount > 0 {
				m.queuedCount--
			}
			leaseID := c.grantLeaseLocked(head.mountID)
			head.ch <- leaseID
			return false, time.Time{}
		}

		c.sweepQueued = false
		if len(head.doneChs) == 0 && !c.allActiveMountsScannedOrQueuedLocked() {
			continue
		}
		c.sweepRunning = true
		c.sweepWaiters = append(c.sweepWaiters, head.doneChs...)
		cycleStart := c.safeWatermarkLocked()
		c.cycleStartTime = time.Time{}
		return true, cycleStart
	}
	if c.activeLeaseID == 0 && !c.sweepRunning && len(c.queue) == 0 {
		c.cycleStartTime = time.Time{}
	}
	return false, time.Time{}
}

func (c *localGCCoordinator) runSweep(cycleStart time.Time) error {
	var firstErr error
	for {
		err := c.sweepFn(cycleStart)
		if firstErr == nil {
			firstErr = err
		}
		c.mu.Lock()
		c.finishSweepLocked(err)
		var runNextSweep bool
		runNextSweep, cycleStart = c.dequeueNextLocked()
		c.mu.Unlock()
		if !runNextSweep {
			return firstErr
		}
	}
}

func (c *localGCCoordinator) finishSweepLocked(err error) {
	c.sweepRunning = false
	c.lastSweepTime = time.Now()
	promoted := make(map[string]bool)
	for _, qItem := range c.queue {
		if !qItem.canceled && !qItem.isSweep && !promoted[qItem.mountID] {
			if m, ok := c.mounts[qItem.mountID]; !ok || c.isMountWithinGraceLocked(m, c.lastSweepTime) {
				qItem.isTier1 = true
				promoted[qItem.mountID] = true
			}
		}
	}
	for _, ch := range c.sweepWaiters {
		ch <- err
	}
	c.sweepWaiters = nil
}
