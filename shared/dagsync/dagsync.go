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

package dagsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/cacheman/protocol"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects/gitobjects"
	"github.com/google/abfs/shared/remote"
)

var Debug = false

// ErrLinkBuildFailed marks a terminal failure after a node exhausts link-build
// retries (wrapping the underlying error).
var ErrLinkBuildFailed = errors.New("link build failed")

func debugLog(logger *log.Logger, format string, v ...any) {
	if Debug {
		logger.Printf(format, v...)
	}
}

const (
	maintenanceRunInterval  = 5 * time.Second
	placeholderNodeTimeout  = 1 * time.Hour
	holdDeniedDuration      = 1 * time.Hour
	holdMissingLinkDuration = 5 * time.Minute
	maxLinkBuildRetries     = 5
	maxFailCooldown         = 10 * time.Minute
	failCooldown            = 5 * time.Second
	waitTickerCooldown      = 10 * time.Millisecond
	maxSkipSetSize          = 1000
)

type NodeState int

const (
	HolderState               NodeState = iota // The node is only a placeholder for the object
	InitialLinkBuildingState                   // The node is going through the initial link generation
	FailedLinkBuildState                       // The node has failed to build the links, it will be retried
	QueuedState                                // The node is ready to be executed and is added to the queue
	BlockedState                               // The node is blocked by one of its dependencies
	RunningState                               // The node is being executed
	FixingLinkValidationState                  // The node failed to execute due to a link validation error, and it is being fixed before re-activating
	FailedState                                // The execution of the node has failed, it will be retried
	maxState                                   // Not a valid state just the last state to have the count
)

func (s NodeState) String() string {
	switch s {
	case HolderState:
		return "placeholder"
	case InitialLinkBuildingState:
		return "link-building"
	case FailedLinkBuildState:
		return "failed-link-building"
	case QueuedState:
		return "queued"
	case BlockedState:
		return "blocked"
	case RunningState:
		return "running"
	case FixingLinkValidationState:
		return "fixing-link-validation"
	case FailedState:
		return "failed"
	default:
		return fmt.Sprintf("unknown-state-%d", s)
	}
}

// blocksParents reports whether a node in state s counts toward its reverse
// dependencies' degree (blocking them from executing until s completes).
func (s NodeState) blocksParents() bool {
	switch s {
	case HolderState, InitialLinkBuildingState:
		return false
	default:
		return true
	}
}

type node struct {
	tag     string
	touch   time.Time
	retries int
	state   NodeState
	// each object can potentially have multiple links to another object (imagine a dir with two files with the same content)
	deps    map[*node]int
	revDeps map[*node]int
	// direct same-ref predecessor per ref key, tracked during linking and updated on bridging
	refPrevs  map[string]*node
	degree    int
	queuedRef int
	request   Request
	priority  QueuePriority
	callbacks []Callback

	// capture error to quickly relay to callbacks and to bubble up
	// to revdeps
	err error
	// cache if the error is permission denied or an exhausted missing link
	permissionDenied bool
	missingLink      bool
	// serialize linkRequest per node so wake-ups cannot race on objType or overlap an in-flight probe
	linking       bool
	relinkPending bool
}

func (n *node) isTerminal() bool {
	return n.permissionDenied || n.missingLink
}

func hasMissingLinkDep(n *node) bool {
	for dep := range n.deps {
		if dep.missingLink {
			return true
		}
	}
	return false
}

func (n *node) String() string {
	return n.tag
}

type DAGSync struct {
	lock           sync.Mutex
	runCtx         context.Context
	stopC          chan struct{}
	stopped        atomic.Bool
	headerProbeSem chan struct{}
	mailbox        *Mailbox
	mailboxLen     atomic.Int32
	updater        ABFSUpdater
	accessor       ObjectAccessor
	onPush         func(entities.Hash, string)
	workersCount   int
	runningCount   int
	nodes          map[string]*node
	// Tracks the latest in-flight node per ref so chained updates to the same ref execute in order.
	lastRefNode             map[string]*node
	stateCounts             []map[string]int64
	brokenLinks             int64
	missingObjects          int64
	queue                   *PriorityQueue
	MaintenanceRunInterval  time.Duration
	FailCooldown            time.Duration
	PlaceholderNodeTimeout  time.Duration
	HoldDeniedDuration      time.Duration
	HoldMissingLinkDuration time.Duration
	MaxLinkBuildRetries     int
	logger                  *log.Logger

	skipMu           sync.Mutex
	skipSet          map[entities.Hash]bool
	offlineThreshold uint64
	peekOffline      func(entities.Hash) (bool, bool)
	sizer            SizeProvider

	pendingJobs sync.WaitGroup

	MailboxDelay time.Duration
}

type ABFSUpdater interface {
	Headers(ctx context.Context, keys []remote.Hash) ([]entities.ObjectHeader, error)
	// PutObject uploads an object and closes reader before returning.
	PutObject(ctx context.Context, key entities.Hash, reader remote.ContentReadCloser) error
	AddMapResult(ctx context.Context, from, to entities.Hash) error
	PutRefs(ctx context.Context, server string, project string, refs []entities.RefHash) error
	XchgRef(ctx context.Context, server string, project string, ref string, desired entities.Hash, current entities.Hash) error
	XchgRefs(ctx context.Context, server string, project string, refs []entities.RefXchg) error
}

type ReadSizeCloser interface {
	io.ReadCloser
	entities.Sizer
}

type ObjectAccessor interface {
	GetObject(ctx context.Context, key entities.Hash) ([]byte, error)
	// OpenBlob is required to return a ReadSizeCloser because the size is needed as a header
	// to the object. If the size isn't provided, all the bytes must be read into memory, which
	// is an issue for concurrent large blobs.
	OpenBlob(ctx context.Context, key entities.Hash) (ReadSizeCloser, error)
}

type SizeProvider interface {
	ObjectSize(ctx context.Context, objectHash entities.Hash) (int64, error)
	BlobSize(ctx context.Context, objectHash entities.Hash) (int64, error)
}

type DagSyncOpts struct {
	Updater      ABFSUpdater
	Accessor     ObjectAccessor
	WorkersCount int

	PeekOffline func(entities.Hash) (bool, bool)
	OnPush      func(entities.Hash, string)

	// If = 0, skipping is disabled.
	// If enabled, the ObjectAccessor must also be a SizeProvider.
	OfflineThreshold uint64
	Logger           *log.Logger
}

func New(opts *DagSyncOpts) *DAGSync {
	counts := make([]map[string]int64, maxState)
	for i := range counts {
		counts[i] = make(map[string]int64, len(requestsTypes))
		for _, r := range requestsTypes {
			counts[i][r.Type()] = 0
		}
	}

	var sizer SizeProvider
	if opts.OfflineThreshold > 0 {
		sizer = opts.Accessor.(SizeProvider)
	}

	logger := opts.Logger
	if logger == nil {
		logger = log.Default()
	}

	probeLimit := opts.WorkersCount
	if probeLimit < 1 {
		probeLimit = 1
	}

	return &DAGSync{
		headerProbeSem:          make(chan struct{}, probeLimit),
		mailbox:                 NewMailbox(),
		updater:                 opts.Updater,
		accessor:                opts.Accessor,
		onPush:                  opts.OnPush,
		nodes:                   make(map[string]*node),
		lastRefNode:             make(map[string]*node),
		queue:                   NewPriorityQueue(),
		stateCounts:             counts,
		workersCount:            opts.WorkersCount,
		FailCooldown:            failCooldown,
		MaintenanceRunInterval:  maintenanceRunInterval,
		PlaceholderNodeTimeout:  placeholderNodeTimeout,
		HoldDeniedDuration:      holdDeniedDuration,
		HoldMissingLinkDuration: holdMissingLinkDuration,
		MaxLinkBuildRetries:     maxLinkBuildRetries,
		logger:                  logger,

		skipSet:          make(map[entities.Hash]bool),
		offlineThreshold: opts.OfflineThreshold,
		peekOffline:      opts.PeekOffline,
		sizer:            sizer,
	}
}

func (d *DAGSync) UpdateLogger(logger *log.Logger) {
	// Don't need a mutex here since we are performing a pointer assignment, which
	// is already atomic
	d.logger = logger
}

func (d *DAGSync) State(tag string) (NodeState, bool) {
	d.lock.Lock()
	defer d.lock.Unlock()

	n := d.nodes[tag]
	if n == nil {
		return 0, false
	}
	return n.state, true
}

// Dump writes the information of all nodes to the given writer (used for debugging purposes).
// It locks the global lock so it should not be used lightly.
func (d *DAGSync) Dump(ctx context.Context, w io.Writer) {
	d.lock.Lock()
	defer d.lock.Unlock()

	_, _ = fmt.Fprintf(w, "Nodes=%d broken=%d missing=%d queue=%d\n", len(d.nodes), d.brokenLinks, d.missingObjects, d.queue.Len())
	i := 0
	for t, n := range d.nodes {
		if ctx.Err() != nil {
			return
		}
		i++
		state := n.state.String()
		if n.state == FailedState {
			state = fmt.Sprintf("%s retries=%d", state, n.retries)
		}
		_, _ = fmt.Fprintf(w, "%d %10f %s %s %s deg=%d rev-dep=", i, time.Since(n.touch).Seconds(), n.request.Type(), state, t, n.degree)
		j := 0
		for m := range n.revDeps {
			j++
			if j > 1 {
				_, _ = fmt.Fprintf(w, ",")
			}
			_, _ = fmt.Fprintf(w, "%s", m)
		}
		_, _ = fmt.Fprintf(w, "\n")
	}
}

// Validate checks the internal state and prints any inconsistentcies to the given writer (used for debugging purposes).
// It locks the global lock so it should not be used lightly.
func (d *DAGSync) Validate(ctx context.Context, w io.Writer, nodeStaleTimeout time.Duration) {
	d.lock.Lock()
	defer d.lock.Unlock()

	errCount := 0
	writeErr := func(format string, a ...any) {
		errCount++
		_, _ = fmt.Fprintf(w, format+"\n", a...)
	}
	degrees := make(map[*node]int)
	for _, n := range d.nodes {
		if ctx.Err() != nil {
			return
		}
		if n.state != QueuedState && n.queuedRef != -1 {
			writeErr("%s is not in queued state but has queuedRef", n)
		}
		switch n.state {
		case QueuedState:
			if n.queuedRef == -1 {
				writeErr("%s is in queued state but queuedRef is nil", n)
			}
			if n.degree != 0 {
				writeErr("%s is in queued state but its degree is %d", n, n.degree)
			}
		case BlockedState:
			// from FixingLinkValidationState, we move directly to BlockedState but the degree might still be 0 until
			// the new dependencies are processed
		case RunningState:
			if time.Since(n.touch) > nodeStaleTimeout {
				writeErr("Running %s takes too long (%s)", n, time.Since(n.touch))
			}
		case HolderState:
			if n.degree != 0 {
				writeErr("%s is a placeholder but has a non-zero degree (%d)", n, n.degree)
			}
		case InitialLinkBuildingState:
			if time.Since(n.touch) > nodeStaleTimeout {
				writeErr("Building links for %s took too long (%s)", n, time.Since(n.touch))
			}
		case FailedLinkBuildState:
			// Allow nodeStaleTimeout past cooldown for disk I/O and the final Headers probe.
			if time.Since(n.touch) > d.failedNodeCooldown(n)+nodeStaleTimeout {
				writeErr("%s in %s for too long (%s)", n, n.state, time.Since(n.touch))
			}
		case FixingLinkValidationState:
			if time.Since(n.touch) > nodeStaleTimeout {
				writeErr("Fixing link validating for %s takes too long (%s)", n, time.Since(n.touch))
			}
		case FailedState:
			var timeout time.Duration
			if n.isTerminal() {
				timeout = d.terminalHoldDuration(n)
			} else {
				timeout = d.failedNodeCooldown(n)
			}
			if time.Since(n.touch) > timeout {
				writeErr("%s in Failed for too long (%s)", n, time.Since(n.touch))
			}
		default:
			writeErr("%s has invalid state %s", n, n.state)
			continue
		}
		for m, c := range n.revDeps {
			if d.nodes[m.tag] == nil {
				writeErr("%s has a rev-deps link to %s which is not part of the graph", n, m)
			}
			if m.deps[n] != c {
				writeErr("%s has a deps link to %s but revs do not match (%d != %d)", m, n, m.deps[n], c)
			}
			if n.state.blocksParents() {
				degrees[m] += c
			}
		}
	}
	for _, n := range d.nodes {
		if ctx.Err() != nil {
			return
		}
		if n.degree != degrees[n] {
			writeErr("%s has a degree of %d, but has observed links of %d", n, n.degree, degrees[n])
		}
	}

	if d.runningCount > d.workersCount {
		writeErr("More jobs (%d) are in running states than expected (%d)", d.runningCount, d.workersCount)
	}
	if errCount == 0 {
		_, _ = fmt.Fprintf(w, "all good!\n")
	}
}

type Stats struct {
	States         map[string]map[string]int64
	BrokenLinks    int64
	MissingObjects int64
}

func (d *DAGSync) Stats() Stats {
	d.lock.Lock()
	defer d.lock.Unlock()

	counts := make(map[string]map[string]int64, maxState)
	for i := 0; i < int(maxState); i++ {
		cc := make(map[string]int64, len(requestsTypes))
		for _, r := range requestsTypes {
			cc[r.Type()] = d.stateCounts[i][r.Type()]
		}
		counts[NodeState(i).String()] = cc
	}
	return Stats{
		States:         counts,
		BrokenLinks:    d.brokenLinks,
		MissingObjects: d.missingObjects,
	}
}

// PendingHashes returns the deduplicated set of object hashes referenced by
// active (non-orphaned, non-terminal) nodes in DAGSync.
func (d *DAGSync) PendingHashes() []entities.Hash {
	if d.stopped.Load() {
		return nil
	}

	d.lock.Lock()
	defer d.lock.Unlock()

	seen := make(map[entities.Hash]struct{}, len(d.nodes))
	for _, n := range d.nodes {
		if n.isTerminal() {
			continue
		}
		if n.state == HolderState && !hasActiveRevDep(n) {
			continue
		}
		collectRequestHashes(n.request, seen)
	}

	if len(seen) == 0 {
		return nil
	}
	res := make([]entities.Hash, 0, len(seen))
	for h := range seen {
		res = append(res, h)
	}
	return res
}

func hasActiveRevDep(n *node) bool {
	for rev := range n.revDeps {
		if !rev.isTerminal() {
			return true
		}
	}
	return false
}

func (d *DAGSync) Send(m Message) {
	debugLog(d.logger, "Sending message %T %+v", m, m)
	d.mailboxLen.Add(1)
	d.mailbox.Send(m)
}

func (d *DAGSync) transit(n *node, state NodeState) {
	debugLog(d.logger, "transit node state %q: %s -> %s", n, n.state, state)
	switch state {
	case QueuedState:
		if n.degree != 0 {
			d.logger.Printf("BUG: dagsync changing state to queued for %s while it has non-zero degree (%d)", n, n.degree)
		}
	case BlockedState:
		// from FixingLinkValidationState, we move directly to BlockedState but the degree might still be 0 until
		// the new dependencies are processed
	case RunningState:
		if n.state != QueuedState {
			d.logger.Printf("BUG: dagsync changing state to running for %s from %s", n, n.state)
		}
		n.relinkPending = false
		d.runningCount++
	case InitialLinkBuildingState:
		if n.state != HolderState {
			d.logger.Printf("BUG: dagsync changing state to Updating for %s from %s", n, n.state)
		}
	case FixingLinkValidationState:
		if n.state != RunningState {
			d.logger.Printf("BUG: dagsync changing state to running for %s from %s", n, n.state)
		}
	}
	switch n.state {
	case RunningState:
		d.runningCount--
		if state != FailedState && state != FixingLinkValidationState {
			d.logger.Printf("BUG: dagsync changing state from Running for %s to %s", n, state)
		}
	}
	n.touch = time.Now()
	d.stateCounts[n.state][n.request.Type()]--
	if n.state == QueuedState {
		debugLog(d.logger, "transit %q - removing node from queue because old state was queued", n)
		d.queue.Remove(n)
		n.queuedRef = -1
	}
	n.state = state
	d.stateCounts[n.state][n.request.Type()]++
	if state == QueuedState {
		debugLog(d.logger, "transit %q - enqueing node because new state is queued state", n)
		d.queue.Push(n)
	}
}

func (d *DAGSync) node(request Request) *node {
	tag := request.String()
	n := d.nodes[tag]
	if n == nil {
		debugLog(d.logger, "node - creating new node for %q", request)
		d.stateCounts[HolderState][request.Type()]++
		n = &node{
			tag:       tag,
			state:     HolderState,
			request:   request,
			deps:      nil,
			revDeps:   nil,
			queuedRef: -1,
			touch:     time.Now(),
			priority: QueuePriority{
				// priority is set afterwards via setPriorities()
				time: time.Now(),
			},
		}
		d.nodes[tag] = n
	}
	return n
}

// Run the function, in case of panic, recover and return it as error
func try(f func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic occurred: %v", r)
		}
	}()
	return f()
}

func (d *DAGSync) failedNodeCooldown(n *node) time.Duration {
	cooldown := d.FailCooldown * time.Duration(n.retries)
	if cooldown > maxFailCooldown {
		cooldown = maxFailCooldown
	}
	return cooldown
}

func (d *DAGSync) executedCallback(n *node, err error) {
	for i, cb := range n.callbacks {
		debugLog(d.logger, "calling exec-callback #%d for %q", i, n)
		go cb(err)
	}
}

// runNext gets the next highest-priority node from the queue and executes it.
// It returns false if there are no more jobs in the queue or if the maximum number of concurrent runs has been reached.
func (d *DAGSync) runNext(ctx context.Context) bool {
	defer func() {
		if r := recover(); r != nil {
			d.logger.Printf("panic occurred runNext(): %v\n%s", r, string(debug.Stack()))
		}
	}()

	d.lock.Lock()
	defer d.lock.Unlock()

	if d.queue.Len() == 0 {
		return false
	}
	if d.runningCount >= d.workersCount {
		return false
	}

	n := d.queue.Peek()

	// Every return of true below must change the queue: run() calls runNext in a
	// tight loop on the goroutine that drains the mailbox, so an unchanged head
	// spins at 100% CPU and blocks all other dagsync work and shutdown.
	if n.state != QueuedState {
		d.logger.Printf("BUG: runNext %q - node is at head of queue but isn't in queued state (%s); dropping it from the queue", n, n.state)
		d.queue.Pop()
		return true
	}
	if n.degree > 0 {
		d.logger.Printf("BUG: runNext %q - expected %s to have zero deps but has %d; blocking it", n, n, n.degree)
		d.transit(n, BlockedState)
		return true
	}
	if n.degree < 0 {
		// The count is already wrong (maintain() resets it the same way). Run the
		// node: if a dependency is still missing, the server rejects the upload
		// with ErrObjectLinkValidation and handleMissingLinks re-links it.
		d.logger.Printf("BUG: runNext %q - expected %s to have zero deps but has %d; resetting to 0", n, n, n.degree)
		n.degree = 0
	}

	d.transit(n, RunningState)
	go d.execute(ctx, n)
	return true
}

func (d *DAGSync) execute(ctx context.Context, n *node) {
	debugLog(d.logger, "execute node %q", n)

	skipped := d.shouldSkip(n)
	var err error
	if !skipped {
		err = try(func() error { return n.request.Execute(ctx, d.updater, d.accessor) })
	}
	var alreadyRemote bool
	var probeErr error
	var localMiss *localMissingError
	if errors.As(err, &localMiss) && d.updater != nil {
		if putObj, ok := n.request.(*PutObjectRequest); ok {
			d.lock.Lock()
			shouldProbe := d.MaxLinkBuildRetries <= 0 || n.retries >= d.MaxLinkBuildRetries
			d.lock.Unlock()
			if shouldProbe {
				exists, pErr := d.probeRemoteExists(putObj.Key())
				if exists {
					alreadyRemote = true
					err = nil
				} else {
					probeErr = pErr
				}
			}
		}
	}
	d.Send(&executed{node: n, skipped: skipped, err: err, alreadyRemote: alreadyRemote, probeErr: probeErr})
}

// maintain iterates over the nodes and does:
// * removes stale placeholder nodes
// * removes nodes failed due to permission denied
func (d *DAGSync) maintain() {
	for _, n := range d.nodes {
		switch n.state {
		case HolderState:
			if len(n.deps) == 0 && len(n.revDeps) == 0 && time.Since(n.touch) > d.PlaceholderNodeTimeout {
				// moved to debug log because we haven't seen missing node issues recently, and this is now a frequent case with blobs
				// successfully uploading and then having placeholders created when they are later referenced
				debugLog(d.logger, "maintain %q - deleting node because it's a placeholder and has no deps or rev deps and is untouched longer than placeholder node timeout, %s", n, d.PlaceholderNodeTimeout)
				d.delete(n)
			}
		case FailedState:
			if n.isTerminal() && time.Since(n.touch) > d.terminalHoldDuration(n) {
				debugLog(d.logger, "maintain %q - deleting terminal failed node in FailedState untouched longer than hold duration, %s", n, d.terminalHoldDuration(n))

				// Clean up rev deps and also transition them to Failed.
				for m, c := range n.revDeps {
					m.degree -= c
					// paranoia/defensive code: this shouldn't happen but ensuring invariants aren't nonsense
					if m.degree < 0 {
						debugLog(d.logger, "maintain %q - degree became negative (%d) when removing revDep on %q", m, m.degree, n)
						m.degree = 0
					}
					delete(m.deps, n)
					if m.state != FailedState {
						d.failNodeTerminal(m, n.err, n.permissionDenied, make(map[*node]bool))
					}
				}
				for m := range n.deps {
					delete(m.revDeps, n)
				}
				d.delete(n)
			}
		}
	}
}

func (d *DAGSync) delete(n *node) {
	debugLog(d.logger, "deleting node %s in %s state", n, n.state)
	d.stateCounts[n.state][n.request.Type()]--
	if n.state == RunningState {
		d.runningCount--
	}
	for _, rk := range refKeys(n.request) {
		if d.lastRefNode[rk] == n {
			delete(d.lastRefNode, rk)
		}
	}
	delete(d.nodes, n.tag)
}

func (d *DAGSync) schedule(delay time.Duration, n *node, f func()) {
	d.pendingJobs.Add(1)
	initTouch := n.touch
	initState := n.state

	go func() {
		defer d.pendingJobs.Done()

		if delay > 0 {
			select {
			case <-time.NewTimer(delay).C:
			case <-d.stopC:
				return
			}
		}
		if d.stopped.Load() {
			return
		}

		d.lock.Lock()
		touched := initTouch != n.touch
		currentState := n.state
		d.lock.Unlock()

		// The node's state has changed since it was scheduled, skip the task...
		if touched {
			d.logger.Printf("Scheduled task for %s will be ignored because it is touched since it was scheduled (current-state=%s, init-state=%s)", n, currentState, initState)
			return
		}

		f()
	}()

}

func (d *DAGSync) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			d.mailbox.Close()
			// Drain all messages in the mailbox
			for range d.mailbox.Receive() {
			}
			return
		case m := <-d.mailbox.Receive():
			if d.MailboxDelay > 0 {
				time.Sleep(d.MailboxDelay)
			}
			debugLog(d.logger, "Received message %T %+v", m, m)
			d.mailboxLen.Add(-1)
			d.handle(m)
			for d.runNext(ctx) {
			}
		}
	}
}

func (d *DAGSync) handle(m Message) {
	defer func() {
		if r := recover(); r != nil {
			d.logger.Printf("panic occurred handle(): %v\n%s", r, string(debug.Stack()))
		}
	}()

	d.lock.Lock()
	defer d.lock.Unlock()

	switch r := m.(type) {
	case *newRequest:
		d.handleNewRequest(r)
	case *requestLinked:
		d.handleRequestLinked(r)
	case *executed:
		d.handleExecuted(r)
	case *retryFailedNode:
		d.handleRetryFailedNode(r)
	case *runMaintenance:
		d.maintain()
	default:
		log.Printf("unknown message type %T: %v", m, m)
	}
}

// setPriorities propogates the priorities recursively to all dependencies
func (d *DAGSync) setPriorities(n *node, priority RequestPriority) {
	if n.priority.priority >= priority {
		return
	}
	n.priority.priority = priority
	if n.queuedRef != -1 {
		d.queue.Update(n, priority)
	}
	for m := range n.deps {
		d.setPriorities(m, priority)
	}
}

func (d *DAGSync) handleNewRequest(r *newRequest) {
	n := d.node(r.request)
	d.setPriorities(n, r.priority)

	// short-circuit if we know the request has failed terminally
	if n.permissionDenied || (n.missingLink && hasMissingLinkDep(n)) {
		for _, cb := range r.callbacks {
			go cb(n.err)
		}
		return
	}

	// If a missing-link node is explicitly re-requested (and none of its deps are
	// still missing), clear the terminal flag and retry immediately.
	if n.missingLink {
		n.missingLink = false
		n.err = nil
		n.retries = 0
		n.callbacks = append([]Callback(nil), r.callbacks...)
		if len(n.deps) == 0 {
			// Stay in a blocking state so revDeps' degrees remain consistent.
			d.transit(n, FailedLinkBuildState)
			d.schedule(0, n, func() { d.linkRequest(n, false) })
		} else {
			d.activate(n)
		}
		return
	}

	n.callbacks = append(n.callbacks, r.callbacks...)

	switch n.state {
	case FailedState:
		n.retries = 0
		d.activate(n)
		return
	case FailedLinkBuildState:
		n.retries = 0
		n.touch = time.Now() // invalidate any pending retry timer in schedule()
		if n.linking {
			n.relinkPending = true
			return
		}
		d.schedule(0, n, func() { d.linkRequest(n, false) })
		return
	case InitialLinkBuildingState:
		if n.linking {
			n.relinkPending = true
		}
		return
	case RunningState:
		// If a blob/object is restored while Execute is running (or probing Headers
		// after a local read miss), record a wake-up so the stale miss does not terminate it.
		n.relinkPending = true
		return
	case HolderState:
		// continue linking
	default:
		return
	}

	n.retries = 0
	d.transit(n, InitialLinkBuildingState)

	if putObj, ok := n.request.(*PutObjectRequest); ok && !putObj.IsBlob() {
		// only schedule links for objects that need I/O to calculate their links
		d.schedule(0, n, func() { d.linkRequest(n, false) })
	} else {
		// Shortcut links if the request does not do I/O in Links()
		oldType := n.request.Type()
		links, err := n.request.Links(d.accessor)
		d.handleRequestLinked(&requestLinked{node: n, links: links, err: err, oldType: oldType})
	}
}

func (d *DAGSync) probeRemoteExists(key entities.Hash) (bool, error) {
	d.lock.Lock()
	baseCtx := d.runCtx
	stopC := d.stopC
	d.lock.Unlock()
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if err := baseCtx.Err(); err != nil {
		return false, err
	}
	if d.stopped.Load() {
		return false, context.Canceled
	}
	select {
	case d.headerProbeSem <- struct{}{}:
		defer func() { <-d.headerProbeSem }()
	case <-baseCtx.Done():
		return false, baseCtx.Err()
	case <-stopC:
		return false, context.Canceled
	}
	ctx, cancel := context.WithTimeout(baseCtx, 10*time.Second)
	defer cancel()
	hdrs, err := d.updater.Headers(ctx, []remote.Hash{key})
	if err != nil {
		return false, err
	}
	if len(hdrs) != 1 {
		return false, fmt.Errorf("unexpected header count %d for %s", len(hdrs), key)
	}
	return !hdrs[0].IsEmpty(), nil
}

func (d *DAGSync) linkRequest(n *node, checkRemote bool) {
	d.lock.Lock()
	if d.nodes[n.tag] != n || n.isTerminal() || (n.state != HolderState && n.state != InitialLinkBuildingState && n.state != FailedLinkBuildState) {
		d.lock.Unlock()
		return
	}
	if n.linking {
		n.relinkPending = true
		d.lock.Unlock()
		return
	}
	n.linking = true
	oldType := n.request.Type()
	d.lock.Unlock()

	links, err := n.request.Links(d.accessor)
	alreadyRemote := false
	var probeErr error
	if checkRemote && entities.IsNotExist(err) && d.updater != nil {
		if putObj, ok := n.request.(*PutObjectRequest); ok {
			exists, pErr := d.probeRemoteExists(putObj.Key())
			if exists {
				alreadyRemote = true
				err = nil
			} else {
				probeErr = pErr
			}
		}
	}
	d.Send(&requestLinked{node: n, links: links, err: err, oldType: oldType, alreadyRemote: alreadyRemote, probeErr: probeErr})
}

func (d *DAGSync) handleRequestLinked(r *requestLinked) {
	n, links, err := r.node, r.links, r.err

	relink := n.relinkPending
	n.linking = false
	n.relinkPending = false

	if d.nodes[n.tag] != n || n.isTerminal() || (n.state != HolderState && n.state != InitialLinkBuildingState && n.state != FailedLinkBuildState) {
		return
	}

	// Update type metrics after the stale-state guard so late messages cannot skew stateCounts.
	oldType := r.oldType
	newType := n.request.Type()
	if newType != oldType {
		d.stateCounts[n.state][oldType]--
		d.stateCounts[n.state][newType]++
	}

	if r.alreadyRemote {
		d.detachNodeEdges(n, true)
		d.delete(n)
		d.executedCallback(n, nil)
		return
	}

	wasBlocking := n.state.blocksParents()

	if err != nil {
		if isPermissionDenied(err) {
			d.failNodePermissionDenied(n, err, make(map[*node]bool))
			return
		}
		if relink {
			// A wake-up arrived while this attempt was in flight; ignore the stale failure and retry once.
			n.retries = 0
			if !wasBlocking {
				d.linkRevDeps(n)
			}
			d.transit(n, FailedLinkBuildState)
			d.schedule(0, n, func() { d.linkRequest(n, false) })
			return
		}
		if r.probeErr != nil {
			if isPermissionDenied(r.probeErr) {
				d.failNodePermissionDenied(n, r.probeErr, make(map[*node]bool))
				return
			}
			// Remote reachability could not be confirmed; keep blocking parents and
			// retry the probe with backoff instead of expiring or discarding refs.
			d.logger.Printf("failed to probe remote headers for node %q, request %s (retried=%d), err: %s", n, n.request, n.retries, r.probeErr)
			n.retries++
			if !wasBlocking {
				d.linkRevDeps(n)
			}
			d.transit(n, FailedLinkBuildState)
			d.schedule(d.failedNodeCooldown(n), n, func() { d.linkRequest(n, true) })
			return
		}
		d.logger.Printf("failed to load links node %q, request %s (retried=%d), err: %s", n, n.request, n.retries, err)
		n.retries++
		// Non-ErrNotExist errors (e.g. corrupt decode or local I/O) are also bounded
		// and expired here so they cannot hold parents in BlockedState forever; the
		// original err is preserved and remote Headers is only probed on ErrNotExist.
		if d.MaxLinkBuildRetries > 0 && n.retries > d.MaxLinkBuildRetries {
			d.failNodeMissingLink(n, err, make(map[*node]bool))
			return
		}
		if !wasBlocking {
			d.linkRevDeps(n)
		}
		d.transit(n, FailedLinkBuildState)
		// Probe remote once the retry cap is reached (or every retry if unbounded) to avoid redundant RPCs.
		checkRemote := d.MaxLinkBuildRetries <= 0 || n.retries >= d.MaxLinkBuildRetries
		d.schedule(d.failedNodeCooldown(n), n, func() { d.linkRequest(n, checkRemote) })
		return
	}

	n.retries = 0
	if len(links) > 0 {
		n.deps = make(map[*node]int, len(links))
	}

	for _, link := range links {
		if link.IsZero() {
			continue
		}
		m := d.node(NewObjectRequest(link))
		d.addDependency(n, m)
		if d.nodes[n.tag] != n || n.isTerminal() {
			return
		}
	}
	// Serialize updates to the same ref so a newer update cannot execute before an older one.
	for _, rk := range refKeys(n.request) {
		if prev := d.lastRefNode[rk]; prev != nil && prev != n && d.nodes[prev.tag] == prev {
			if n.refPrevs == nil {
				n.refPrevs = make(map[string]*node)
			}
			n.refPrevs[rk] = prev
			d.addDependency(n, prev)
			if d.nodes[n.tag] != n || n.isTerminal() {
				return
			}
		}
		d.lastRefNode[rk] = n
	}

	if !wasBlocking {
		d.linkRevDeps(n)
	}
	d.activate(n)
}

func (d *DAGSync) cleanupNodeEdges(n *node, wakeMissingLink bool) {
	debugLog(d.logger, "execute for %q, going to lower degree of rev deps", n)
	for m, c := range n.revDeps {
		if m.deps[n] != c {
			d.logger.Printf("BUG: execute - %s has a deps link to %s but revs do not match (%d != %d)", m, n, m.deps[n], c)
		}
		m.degree -= c
		debugLog(d.logger, "execute lowering %q degree by %d because %q executed. degree after: %d", m, c, n, m.degree)
		m.deps[n] -= c
		if m.deps[n] == 0 {
			delete(m.deps, n)
		}
		if m.degree == 0 && m.state == BlockedState {
			d.transit(m, QueuedState)
		} else if wakeMissingLink && m.state == FailedState && m.missingLink && !m.permissionDenied && !hasMissingLinkDep(m) {
			// A missing child succeeded before this parent expired; reactivate the parent
			// (dropping already-fired callbacks) so recovery cascades up the DAG.
			m.missingLink = false
			m.err = nil
			m.retries = 0
			m.callbacks = nil
			d.activate(m)
		}
	}
	for m, c := range n.deps {
		if m.revDeps[n] != c {
			d.logger.Printf("BUG: execute - %s has a revDeps link to %s but revs do not match (%d != %d)", m, n, m.revDeps[n], c)
		}
		m.revDeps[n] -= c
		debugLog(d.logger, "execute lowering (%s).revDeps[%s] by %d because %q executed. m.revDeps[n] after: %d", m, n, c, n, m.revDeps[n])
		if m.revDeps[n] == 0 {
			delete(m.revDeps, n)
		}
	}
}

func (d *DAGSync) handleExecuted(e *executed) {
	n, skipped, err := e.node, e.skipped, e.err

	// If we are skipped, then all of our reverse dependencies also need to be
	// skipped.
	if skipped {
		for m := range n.revDeps {
			d.skip(m.request.Key())
		}
	}

	if n.state != RunningState {
		d.logger.Printf("Expected %s be in %s but it is in %s", n, RunningState, n.state)
		return
	}

	relink := n.relinkPending
	n.relinkPending = false

	if e.alreadyRemote {
		d.cleanupNodeEdges(n, true)
		d.delete(n)
		d.executedCallback(n, nil)
		return
	}

	if err != nil {
		d.handleFailedExec(n, err, e.probeErr, relink)
		return
	}

	// reaching here means success
	if d.onPush != nil {
		if !skipped {
			d.onPush(n.request.Key(), n.request.Type())
		}
	}

	d.cleanupNodeEdges(n, !skipped)
	d.delete(n)
	d.executedCallback(n, nil)
}

func isPermissionDenied(err error) bool {
	if err == nil {
		return false
	}
	if s, ok := status.FromError(err); ok && s.Code() == codes.PermissionDenied {
		return true
	}
	var permErr *remote.ErrPermissionDenied
	return errors.As(err, &permErr)
}

func (d *DAGSync) terminalHoldDuration(n *node) time.Duration {
	if n.permissionDenied {
		return d.HoldDeniedDuration
	}
	return d.HoldMissingLinkDuration
}

func (d *DAGSync) linkRevDeps(n *node) {
	for m, c := range n.revDeps {
		m.degree += c
		if m.degree == c && (m.state == QueuedState || m.state == FixingLinkValidationState) {
			d.transit(m, BlockedState)
		}
	}
}

func (d *DAGSync) failNodePermissionDenied(n *node, err error, visited map[*node]bool) {
	d.failNodeTerminal(n, err, true, visited)
}

func (d *DAGSync) failNodeMissingLink(n *node, err error, visited map[*node]bool) {
	if err != nil && !errors.Is(err, ErrLinkBuildFailed) {
		err = fmt.Errorf("%w: %w", ErrLinkBuildFailed, err)
	}
	d.failNodeTerminal(n, err, false, visited)
}

// detachNodeEdges drops edges for n, decrementing parent degrees only if n was counted in them.
func (d *DAGSync) detachNodeEdges(n *node, wakeMissingLink bool) {
	if n.state.blocksParents() {
		d.cleanupNodeEdges(n, wakeMissingLink)
		return
	}
	for m, c := range n.revDeps {
		m.deps[n] -= c
		if m.deps[n] == 0 {
			delete(m.deps, n)
		}
	}
	for m, c := range n.deps {
		m.revDeps[n] -= c
		if m.revDeps[n] == 0 {
			delete(m.revDeps, n)
		}
	}
}

// bridgeRefChain reconnects same-ref predecessors to successors and restores
// lastRefNode when a failed ref node is removed while earlier updates for the
// same ref are still in flight.
func (d *DAGSync) bridgeRefChain(n *node) {
	for rk, prev := range n.refPrevs {
		if prev == nil || d.nodes[prev.tag] != prev {
			delete(n.refPrevs, rk)
		}
	}
	for rev := range n.revDeps {
		if d.nodes[rev.tag] != rev {
			continue
		}
		for rk, rp := range rev.refPrevs {
			if rp != n {
				continue
			}
			if prev := n.refPrevs[rk]; prev != nil {
				rev.refPrevs[rk] = prev
				if rev.deps[prev] == 0 {
					d.addDependency(rev, prev)
				}
			} else {
				delete(rev.refPrevs, rk)
			}
		}
	}
	for rk, prev := range n.refPrevs {
		if d.lastRefNode[rk] == n {
			d.lastRefNode[rk] = prev
		}
	}
}

func (d *DAGSync) failNodeTerminal(n *node, err error, permissionDenied bool, visited map[*node]bool) {
	if visited[n] || n.permissionDenied || (!permissionDenied && n.missingLink) {
		return
	}
	visited[n] = true
	debugLog(d.logger, "stopping retry of %s and its revdeps (permissionDenied=%t): %v", n, permissionDenied, err)

	if permissionDenied {
		n.permissionDenied = true
	} else {
		n.missingLink = true
	}
	n.err = err

	if !permissionDenied && len(refKeys(n.request)) > 0 {
		// Ref updates do not need to be retained in FailedState on a missing link:
		// holding or propagating them would poison newer healthy updates on the same ref.
		d.bridgeRefChain(n)
		d.detachNodeEdges(n, false)
		d.transit(n, FailedState)
		d.delete(n)
		d.executedCallback(n, err)
		return
	}

	// If the node was not previously counted in revDeps degrees, increment them
	// so they match n transitioning to FailedState (where blocksParents() == true).
	if !n.state.blocksParents() {
		d.linkRevDeps(n)
	}

	for m := range n.revDeps {
		d.failNodeTerminal(m, err, permissionDenied, visited)
	}

	d.transit(n, FailedState)
	d.executedCallback(n, err)
}

func (d *DAGSync) handleFailedExec(n *node, err error, probeErr error, relink bool) {
	if isPermissionDenied(err) {
		d.failNodePermissionDenied(n, err, make(map[*node]bool))
		return
	}
	n.retries++
	var linkErr *remote.ErrObjectLinkValidation
	var mismatchErr *remote.ErrRefMismatch
	var tooLargeErr *remote.ErrMessageTooLarge
	var localMiss *localMissingError
	if errors.As(err, &linkErr) && len(linkErr.MissingLinks) > 0 {
		d.handleMissingLinks(n, linkErr)
		if d.nodes[n.tag] != n || n.isTerminal() {
			return
		}
	} else if errors.As(err, &mismatchErr) || errors.As(err, &tooLargeErr) {
		d.cleanupNodeEdges(n, false)
		d.delete(n)
	} else if errors.As(err, &localMiss) {
		if relink {
			n.retries = 0
			d.transit(n, FailedState)
			d.activate(n)
			return
		}
		if isPermissionDenied(probeErr) {
			d.failNodePermissionDenied(n, probeErr, make(map[*node]bool))
			return
		}
		if probeErr != nil {
			d.logger.Printf("failed to probe remote headers for node %q, request %s (retried=%d), err: %s", n, n.request, n.retries-1, probeErr)
		} else if d.MaxLinkBuildRetries > 0 && n.retries > d.MaxLinkBuildRetries {
			d.failNodeMissingLink(n, localMiss.err, make(map[*node]bool))
			return
		}
		err = localMiss.err
		d.transit(n, FailedState)
		d.schedule(d.failedNodeCooldown(n), n, func() { d.Send(&retryFailedNode{n}) })
	} else {
		d.transit(n, FailedState)
		d.schedule(d.failedNodeCooldown(n), n, func() { d.Send(&retryFailedNode{n}) })
	}
	d.executedCallback(n, err)
}

func (d *DAGSync) handleRetryFailedNode(r *retryFailedNode) {
	n := r.node
	// The retry was scheduled when n failed. A newRequest for the same object
	// may have re-activated n since then, or n may have been deleted. Activating
	// it again would run it twice and lower its parents' degree twice.
	if d.nodes[n.tag] != n || n.state != FailedState {
		debugLog(d.logger, "ignoring stale retry for %q in %s state", n, n.state)
		return
	}
	d.activate(n)
}

// addDependency sets up the dependency between parent n and child m.
// It updates deps/revDeps and the degree of the parent if the child is already linked.
// It's ok for nodes to be linked multiple times because we count links. Sometimes this is
// a real use case like a dir containing 2 files with the same content.
func (d *DAGSync) addDependency(n, m *node) {
	if m.permissionDenied {
		d.failNodePermissionDenied(n, m.err, make(map[*node]bool))
		return
	}

	d.setPriorities(m, n.priority.priority)

	if n.deps == nil {
		n.deps = make(map[*node]int)
	}
	if m.revDeps == nil {
		m.revDeps = make(map[*node]int)
	}
	m.revDeps[n]++
	n.deps[m]++
	if m.state.blocksParents() {
		n.degree++
		if n.degree > 0 && n.state == QueuedState {
			d.transit(n, BlockedState)
		}
	}
	// Propagate after inserting the edge so hasMissingLinkDep sees m while it is held in FailedState.
	if m.missingLink {
		d.failNodeMissingLink(n, m.err, make(map[*node]bool))
	}
}

func (d *DAGSync) handleMissingLinks(n *node, linkErr *remote.ErrObjectLinkValidation) {
	d.transit(n, FixingLinkValidationState)
	for _, link := range linkErr.MissingLinks {
		debugLog(d.logger, "server rejected %s for broken link %s", n.tag, link)
		d.brokenLinks++
		newReq := NewObjectRequest(link)
		m := d.node(newReq)
		// it's ok to call this even if there is already a dependency link between the nodes
		d.addDependency(n, m)
		if d.nodes[n.tag] != n || n.isTerminal() {
			return
		}

		// if node m isn't in holder state, it is already in the graph but probably just wasn't properly
		// linked to the current node
		if m.state == HolderState {
			d.Send(&newRequest{request: newReq, priority: n.priority.priority})
		}
	}
	// we want to send node to blocked state instead of calling d.activate() because the dependencies might need time to get out
	// of the placeholder state. activate() would try to retry the node immediately since the degree hasn't yet incremented
	d.transit(n, BlockedState)
}

func (d *DAGSync) Start(ctx context.Context) {
	d.stopped.Store(false)
	d.lock.Lock()
	d.runCtx = ctx
	d.stopC = make(chan struct{})
	d.lock.Unlock()

	d.pendingJobs.Add(1)
	go func() {
		defer d.pendingJobs.Done()
		ticker := time.NewTicker(d.MaintenanceRunInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if d.stopped.Load() {
					return
				}
				d.Send(&runMaintenance{})
			case <-d.stopC:
				return
			}
		}
	}()

	d.run(ctx)

	d.stopped.Store(true)
	close(d.stopC)
	d.pendingJobs.Wait()
}

// activate tells dagsync that we want to try uploading the node. It moves a node to a Queued or Blocked state depending on if there are unmet dependencies.
//
// This state transition is done regardless of the current state. Therefore, checks should be performed before calling it and likely only 1 calling location per source state
// should exist to prevent race conditions.
//
// The lock should be acquired before this function is called.
func (d *DAGSync) activate(n *node) {
	if n.isTerminal() {
		return
	}
	if n.degree == 0 {
		debugLog(d.logger, "activate sending node %q to queued state becuase it has degree 0", n)
		d.transit(n, QueuedState)
	} else {
		debugLog(d.logger, "activate sending node %q to blocked state becuase it has degree non-zero", n)
		d.transit(n, BlockedState)
	}
}

func (d *DAGSync) PutBlob(key entities.Hash) fmt.Stringer {
	r := &PutObjectRequest{hash: key, objType: entities.ObjectTypeBlob}
	d.Send(&newRequest{request: r})
	return r
}

func (d *DAGSync) PutTree(key entities.Hash) fmt.Stringer {
	r := &PutObjectRequest{hash: key, objType: gitobjects.ObjectTypeDir}
	d.Send(&newRequest{request: r})
	return r
}

func (d *DAGSync) PutObject(key entities.Hash) fmt.Stringer {
	r := &PutObjectRequest{hash: key}
	d.Send(&newRequest{request: r})
	return r
}

func (d *DAGSync) AddMapResult(from, to entities.Hash) fmt.Stringer {
	r := &AddMapRequest{from: from, to: to}
	d.Send(&newRequest{request: r})
	return r
}

func (d *DAGSync) PutRefs(server string, project string, refs []entities.RefHash, callbacks ...Callback) fmt.Stringer {
	r := &PutRefsRequest{server: server, project: project, refs: refs}
	d.Send(&newRequest{request: r, callbacks: callbacks})
	return r
}

func (d *DAGSync) XchgRef(server string, project string, ref string, desired, current entities.Hash, callbacks ...Callback) fmt.Stringer {
	return d.XchgRefs(server, project, []entities.RefXchg{
		{
			Ref:     ref,
			Current: current,
			Desired: desired,
		},
	}, callbacks...)
}

func (d *DAGSync) XchgRefs(server string, project string, refs []entities.RefXchg, callbacks ...Callback) fmt.Stringer {
	r := &XchgRefsRequest{server: server, project: project, refs: refs}
	d.Send(&newRequest{request: r, callbacks: callbacks})
	return r
}

func (d *DAGSync) Phony(priority RequestPriority, objects []entities.Hash, callback Callback) fmt.Stringer {
	r := &PhonyRequest{links: objects}
	d.Send(&newRequest{request: r, priority: priority, callbacks: []Callback{callback}})
	return r
}

type WaitResult = protocol.WaitResult

// idleLocked returns true iff dagsync has no active work in flight.
// d.lock must be held by caller.
func (d *DAGSync) idleLocked() bool {
	if d.stopped.Load() {
		return true
	}

	if d.mailboxLen.Load() > 0 {
		return false
	}

	for _, s := range []NodeState{RunningState, QueuedState, InitialLinkBuildingState, FixingLinkValidationState} {
		if d.countNodesInState(s) > 0 {
			return false
		}
	}

	return true
}

func (d *DAGSync) countNodesInState(s NodeState) int64 {
	sum := int64(0)
	for _, n := range d.stateCounts[s] {
		sum += n
	}
	return sum
}

func (d *DAGSync) snapshotWaitResult() WaitResult {
	d.lock.Lock()
	defer d.lock.Unlock()

	return WaitResult{
		Idle:    d.idleLocked(),
		Blocked: d.countNodesInState(BlockedState),
		Failed:  d.countNodesInState(FailedState),
	}
}

// Wait() returns when dagsync is idle or the timeoutDuration is reached,
// reporting whether dagsync is idle along with the number of blocked and failed nodes.
func (d *DAGSync) Wait(timeoutDuration time.Duration) WaitResult {
	if res := d.snapshotWaitResult(); res.Idle {
		return res
	}

	timeoutTime := time.Now().Add(timeoutDuration)
	ticker := time.NewTicker(waitTickerCooldown)
	defer ticker.Stop()

	for {
		t := <-ticker.C

		res := d.snapshotWaitResult()
		if res.Idle || t.After(timeoutTime) {
			return res
		}
	}
}

func (d *DAGSync) skipSetPut(hash entities.Hash) {
	d.skipMu.Lock()
	defer d.skipMu.Unlock()

	// We can safely clear the map at any time. Too-Big objects will
	// get their size queried again.
	if len(d.skipSet) >= maxSkipSetSize {
		clear(d.skipSet)
	}
	d.skipSet[hash] = true
}

func (d *DAGSync) skipSetGet(hash entities.Hash) bool {
	d.skipMu.Lock()
	defer d.skipMu.Unlock()

	return d.skipSet[hash]
}

func (d *DAGSync) skip(hash entities.Hash) {
	d.skipSetPut(hash)
}

func (d *DAGSync) objectSize(n *node) (int64, error) {
	objReq, isObjReq := n.request.(*PutObjectRequest)
	if !isObjReq {
		// ignore size for anything else
		return 0, nil
	}

	hash := n.request.Key()
	if objReq.IsBlob() {
		sz, err := d.sizer.BlobSize(context.Background(), hash)
		if err != nil {
			return 0, fmt.Errorf("could not get blob size for %v", hash)
		}
		return sz, err
	}

	// objReq is an object
	sz, err := d.sizer.ObjectSize(context.Background(), hash)
	if err != nil {
		return 0, fmt.Errorf("could not get object size for %v", hash)
	}
	return sz, err
}

func (d *DAGSync) shouldSkip(n *node) bool {
	// Bail early if we have an unconfigured size threshold.
	if d.offlineThreshold == 0 {
		return false
	}

	hash := n.request.Key()

	// Do we already have it marked skipped?
	if d.skipSetGet(hash) {
		return true
	}

	// Was this object's offline status determined elsewhere?
	// We do not need to notify in this case.
	if d.peekOffline != nil {
		offline, found := d.peekOffline(hash)
		if found && offline {
			d.skipSetPut(hash)
			return true
		}
	}

	// Does this object violate size constraints?
	sz, err := d.objectSize(n)
	if err != nil {
		d.logger.Printf("shouldSkip err: %v\n", err)
		return false
	}
	tooBig := uint64(sz) > d.offlineThreshold

	if tooBig {
		d.skip(hash)
	}

	return tooBig
}
