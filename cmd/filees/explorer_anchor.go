//go:build !nocfapi

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"filees/pkg/client"
	contract "filees/pkg/contract/v1"
	"filees/pkg/talk"
)

// The daemon's half of the Explorer anchor (native/filees-cfapi/README.md).
//
// The helper knows the shell and nothing else. When someone opens a
// placeholder it asks, in one line, for the bytes behind an identity (a path
// in the repository). The order here was measured against real Subversion
// (implementation notes (not distributed)):
//
//  1. fetch: the file at a pinned revision is written to a temporary file and
//     that path goes back; the helper hands the bytes to Windows and the
//     application's open completes.
//  2. hydrated: the placeholder is now whole on disk. Only now may Subversion
//     read it - reading a partial placeholder would ask for it again - so only
//     now is the path adopted into the working copy at the same revision.
//  3. revert: the helper, being the connected provider, turns the placeholder
//     into an ordinary file of the working copy. An application holding the
//     file makes Windows refuse; the daemon asks again later.
//     Experimental Shell mode instead retains the adopted file locally;
//     the observer confirms SVN status with a guarded USN metadata update.
//
// Two rules decide the shape of this file:
//
//   - the helper's output must be drained continuously and never written to
//     from the reading loop. A blocked pipe stops its callbacks, and every
//     operation in Explorer then waits out the filter's two minute timeout.
//   - fetching, adopting and reverting take as long as they take; each runs in
//     its own goroutine, so a slow one never delays the next request.
type anchorBridge struct {
	treeProbe atomic.Pointer[anchorTreeLane]
	// Experimental Shell mode retains adopted files as fully local CFAPI
	// placeholders. Only the daemon's SVN/USN observer may confirm clean.
	retainLocal bool
	observe     func(context.Context, *anchorBridge)
	onConnected func(context.Context)
	// Private typed transport. The Windows manager binds current authority,
	// writer/scanner and durable completion; a missing hook refuses deletion.
	deletePrepare   func(context.Context, anchorDeleteCallback) error
	deleteComplete  func(context.Context, anchorDeleteCallback) error
	deleteTimeout   time.Duration
	deleteRearm     bool // only a fully receipted/retired product coordinator
	renameTree      func(context.Context, anchorRenameCallback, func(context.Context) error) error
	stateMu         sync.Mutex
	stateID         uint64
	stateWait       map[string]anchorCommandWait
	stopStateWriter func() // kill and reap before releasing the WC metadata guard
	// root is the anchor folder; identities are paths below it.
	root string
	// materialize writes the file at identity to a temporary file and says at
	// which revision it read it.
	materialize       func(ctx context.Context, identity string) (file string, revision int64, err error)
	materializePinned func(context.Context, string, int64, int64) (string, int64, error)
	// adopt takes identity into the working copy at revision, adopting the
	// bytes already on disk. Nil in tests that stop at the fetch.
	adopt func(ctx context.Context, identity string, revision int64) error
	// Independent metadata proof, including when an older helper calls an EOF
	// fragment "hydrated". False means readable partial data, not an error.
	readyToAdopt func(context.Context, string, *int64) (bool, error)
	adopting     map[string]bool // fetchMu: active identity -> another range finished
	// received is advisory activity, emitted only after hydration and adoption.
	// It never authorizes a clean marker, release or publication.
	received func(identity string, revision int64, size *int64)
	guard    *anchorGuard
	log      talk.Logger
	trace    *anchorFetchSession

	fetchMu   sync.Mutex
	revisions map[string]anchorFetched

	// Answers are queued, never written from the reading loop. Writing there
	// is the same mistake as not reading at all. The queue is unbounded on
	// purpose - a fetch in flight is bounded by the filter, and dropping an
	// answer would leave a click hanging.
	queueMu sync.Mutex
	queued  []string
	ready   *sync.Cond
	closed  bool

	// revertRetry is how long to wait before asking again for a file an
	// application still holds. Tests shorten it.
	revertRetry time.Duration
}

type anchorFetched struct {
	identity string
	revision int64
	size     *int64
	reverts  int
}

type anchorCommandWait struct {
	prefix string
	reply  chan string
}

var errAnchorHelperGone = errors.New("explorer anchor helper stopped")

// The helper answers these when asked to revert; both mean "done".
const (
	hresultOK            = "0x00000000"
	hresultNotACloudFile = "0x80070178"
	hresultInUse         = "0x8007018b"
	anchorRevertAttempts = 60
)

// anchorHelperStreams is how a helper process is started. Tests hand over
// plain pipes; the daemon hands over the real process.
type anchorHelperStreams struct {
	tree        *anchorTreeLane
	trace       *anchorFetchSession
	providerPID uint32
	stdout      io.Reader
	stdin       io.WriteCloser
	wait        func() error
	abort       func()
}

// Only Windows installs the optional private read-only lane. No callback
// or mutation travels over it, and older providers do not advertise it.
type anchorTreeLane struct {
	broken atomic.Bool
	probe  func(context.Context, []string) (cfapiAnswer, error)
	close  func()
}

var prepareAnchorTreeLane = func(*exec.Cmd, string) (*anchorTreeLane, func()) { return nil, func() {} }

func startAnchorHelper(ctx context.Context, helper, root string, traces ...*anchorFetchSession) (*anchorHelperStreams, error) {
	return startAnchorWithTreeLane(ctx, helper, root, prepareAnchorTreeLane, traces...)
}

func startAnchorWithTreeLane(ctx context.Context, helper, root string, prepare func(*exec.Cmd, string) (*anchorTreeLane, func()), traces ...*anchorFetchSession) (*anchorHelperStreams, error) {
	if !filepath.IsAbs(helper) || !filepath.IsAbs(root) {
		return nil, errors.New("explorer anchor needs absolute helper and anchor paths")
	}
	command := exec.CommandContext(ctx, helper, "connect", "--root", root)
	var diagnostic *anchorFetchSession
	if len(traces) > 0 {
		diagnostic = traces[0]
	}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !strings.EqualFold(name, "FILEES_CFAPI_FETCH_TRACE") {
			command.Env = append(command.Env, entry)
		}
	}
	if diagnostic != nil {
		command.Env = append(command.Env, "FILEES_CFAPI_FETCH_TRACE=1")
	}
	// Own the output pipe: Wait may run independently without closing the
	// scanner's read end before the remaining ACKs have been drained.
	stdout, output, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	command.Stdout = output
	stdin, err := command.StdinPipe()
	if err != nil {
		_ = stdout.Close()
		_ = output.Close()
		return nil, err
	}
	// A lifecycle stop lets the native provider disconnect cleanly. If its
	// callbacks cannot drain, exec still kills/reaps it after this bounded wait.
	tree, childEnds := prepare(command, root)
	defer childEnds()
	command.Cancel = func() error {
		if tree != nil {
			// A blocked Windows read must not delay exec's kill deadline.
			go tree.close()
		}
		return stdin.Close()
	}
	command.WaitDelay = 10 * time.Second
	if err := command.Start(); err != nil {
		if tree != nil {
			tree.close()
		}
		_ = stdout.Close()
		_ = output.Close()
		_ = stdin.Close()
		return nil, err
	}
	if diagnostic != nil {
		diagnostic.pid.Store(uint32(command.Process.Pid))
		diagnostic.event("provider_started", "", "")
	}
	_ = output.Close()
	exited := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = command.Wait()
		if tree != nil {
			tree.close()
		}
		close(exited)
	}()
	return &anchorHelperStreams{
		tree:        tree,
		trace:       diagnostic,
		providerPID: uint32(command.Process.Pid),
		stdout:      stdout, stdin: stdin,
		wait:  func() error { <-exited; _ = stdout.Close(); return waitErr },
		abort: func() { _ = command.Process.Kill(); <-exited },
	}, nil
}

// serve reads the helper's lines until it stops. It returns when the helper
// ends, which is also how the daemon takes an anchor offline: close stdin.
func (bridge *anchorBridge) serve(ctx context.Context, streams *anchorHelperStreams) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if bridge.trace == nil {
		bridge.trace = streams.trace
	}
	if bridge.trace != nil {
		defer func() {
			outcome := "native_not_observed_incomplete"
			if bridge.trace.nativeReady.Load() {
				outcome = "provider_stream_ended"
			}
			bridge.trace.event("connection_end", outcome, "")
		}()
	}
	bridge.queueMu.Lock()
	bridge.ready = sync.NewCond(&bridge.queueMu)
	bridge.stopStateWriter = streams.abort
	bridge.queueMu.Unlock()
	if bridge.revertRetry <= 0 {
		bridge.revertRetry = 5 * time.Second
	}
	var writing sync.WaitGroup
	writing.Add(1)
	go func() {
		defer writing.Done()
		bridge.writeAnswers(streams.stdin)
	}()

	var pending sync.WaitGroup
	work := func(run func()) {
		pending.Add(1)
		go func() {
			defer pending.Done()
			run()
		}()
	}
	deletion := newAnchorDeleteTransport(ctx, bridge.deletePrepare, bridge.deleteComplete, bridge.deleteTimeout, work, bridge.enqueue)
	deletion.rearm = bridge.deleteRearm
	renames := newAnchorRenameTransport(ctx, bridge.renameTree, work, bridge.enqueue)
	if bridge.observe != nil {
		work(func() { bridge.observe(ctx, bridge) })
	}
	reader := bufio.NewScanner(streams.stdout)
	connected := false
	var providerFailure error
	reader.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for reader.Scan() {
		line := reader.Text()
		switch {
		case strings.HasPrefix(line, "fetch-timing\t"):
			bridge.trace.native(strings.TrimPrefix(line, "fetch-timing\t"))
		case strings.HasPrefix(line, "rename-request\t"), strings.HasPrefix(line, "rename-complete\t"), strings.HasPrefix(line, "rename-acked\t"):
			renames.receive(line)
		case strings.HasPrefix(line, "delete-request\t"), strings.HasPrefix(line, "delete-complete\t"), strings.HasPrefix(line, "delete-acked\t"):
			deletion.receive(line)
		case strings.HasPrefix(line, "directory-set\t"), strings.HasPrefix(line, "state-set\t"), strings.HasPrefix(line, "stream-set\t"), strings.HasPrefix(line, "release-prepared\t"), strings.HasPrefix(line, "release-restored\t"), strings.HasPrefix(line, "tree-set\t"), strings.HasPrefix(line, "tree-moved\t"), strings.HasPrefix(line, "tree-identity\t"):
			fields := strings.Split(line, "\t")
			if len(fields) == 3 {
				bridge.stateMu.Lock()
				if waiter, ok := bridge.stateWait[fields[1]]; ok && waiter.prefix == fields[0] {
					select {
					case waiter.reply <- fields[2]:
					default:
					}
				}
				bridge.stateMu.Unlock()
			}
		case strings.HasPrefix(line, "fetch\t"):
			request, ok := parseAnchorFetch(line)
			if !ok {
				bridge.answer(request.id, "", errors.New("malformed fetch request"))
				continue
			}
			requestCtx := bridge.trace.request(ctx, request)
			if refusal := bridge.guard.allow(request.process, request.identity, time.Now()); refusal != nil {
				bridge.trace.event("request_refused", "guard", request.id)
				bridge.answer(request.id, "", refusal)
				continue
			}
			work(func() { bridge.handle(requestCtx, request) })
		case strings.HasPrefix(line, "fetched\t"), strings.HasPrefix(line, "hydrated\t"):
			fields := strings.Split(line, "\t")
			// New helpers report every completed range. Legacy EOF candidates
			// also go through the independent residency gate. Never accept a
			// mismatched identity or a new candidate without that gate.
			bridge.fetchMu.Lock()
			fetched, exists := bridge.revisions[fields[1]]
			bridge.fetchMu.Unlock()
			if len(fields) == 3 && exists && fields[2] == fetched.identity && (fields[0] == "hydrated" || bridge.readyToAdopt != nil) {
				work(func() { bridge.hydrated(ctx, fields[1]) })
			}
		case strings.HasPrefix(line, "reverted\t"):
			fields := strings.Split(line, "\t")
			if len(fields) == 3 {
				work(func() { bridge.reverted(ctx, fields[1], fields[2]) })
			}
		default:
			var receipt cfapiAnswer
			if json.Unmarshal([]byte(line), &receipt) == nil && !receipt.OK && receipt.Error != "" && len(line) <= 4096 {
				providerFailure = fmt.Errorf("Windows provider: %s (%s)", receipt.Error, receipt.HResult)
			}
			if !connected && receipt.OK && receipt.Detail == "connected" {
				connected = true
				if streams.tree != nil {
					if slices.Contains(receipt.Features, "tree_channel_v1") {
						bridge.treeProbe.Store(streams.tree)
					} else {
						streams.tree.close()
					}
				}
				if bridge.onConnected != nil {
					work(func() { bridge.onConnected(ctx) })
				}
			}
			if receipt.OK && receipt.Detail == "tree_channel_closing" && streams.tree != nil {
				bridge.treeProbe.Store(nil)
				go streams.tree.close()
			}
		}
	}
	// Answers still in flight are written to a stream that may already be
	// closed; that is harmless, and waiting for them keeps the goroutines from
	// outliving the anchor.
	cancel()
	if streams.tree != nil {
		bridge.treeProbe.Store(nil)
		streams.tree.close()
	}
	pending.Wait()
	bridge.queueMu.Lock()
	bridge.closed = true
	bridge.ready.Broadcast()
	bridge.queueMu.Unlock()
	writing.Wait()
	_ = streams.stdin.Close()
	if streams.wait != nil {
		if err := streams.wait(); err != nil {
			if providerFailure != nil {
				return fmt.Errorf("%w: %v: %v", errAnchorHelperGone, err, providerFailure)
			}
			return fmt.Errorf("%w: %v", errAnchorHelperGone, err)
		}
	}
	if providerFailure != nil {
		return fmt.Errorf("%w: %v", errAnchorHelperGone, providerFailure)
	}
	if err := reader.Err(); err != nil {
		return err
	}
	return errAnchorHelperGone
}

type anchorFetch struct {
	id       string
	offset   int64
	length   int64
	identity string
	process  string
}

func parseAnchorFetch(line string) (anchorFetch, bool) {
	fields := strings.Split(line, "\t")
	if len(fields) != 5 && len(fields) != 6 {
		return anchorFetch{}, false
	}
	request := anchorFetch{id: fields[1], identity: fields[4]}
	if len(fields) == 6 {
		request.process = fields[5]
	}
	offset, offsetErr := strconv.ParseInt(fields[2], 10, 64)
	length, lengthErr := strconv.ParseInt(fields[3], 10, 64)
	request.offset, request.length = offset, length
	if request.id == "" || offsetErr != nil || lengthErr != nil || offset < 0 || length < 0 || request.identity == "" {
		return request, false
	}
	return request, true
}

func (bridge *anchorBridge) handle(ctx context.Context, request anchorFetch) {
	var err error
	finished := fetchTraceSpan(ctx, "materialize")
	defer func() { finished(err) }()
	if bridge.materialize == nil {
		err = errors.New("materialization unavailable")
		bridge.answer(request.id, "", err)
		return
	}
	var file string
	var revision int64
	approved := bridge.guard.approval(request.process, request.identity)
	// Scheduling only: the existing guard and revision/authority checks still
	// decide whether this read is allowed. Explicit helper hydration is a batch,
	// even when started by a user, and must not take the demand lane.
	if anchorDemandFetch(request.process, approved) {
		ctx = client.WithDemandRead(ctx)
		bridge.trace.event("admission", "demand", request.id)
	} else {
		bridge.trace.event("admission", "background", request.id)
	}
	if approved.revision > 0 {
		if bridge.materializePinned == nil {
			err = errors.New("confirmed revision download unavailable")
		} else {
			file, revision, err = bridge.materializePinned(ctx, request.identity, approved.revision, approved.bytes)
		}
	} else {
		file, revision, err = bridge.materialize(ctx, request.identity)
	}
	if err == nil && !filepath.IsAbs(file) {
		err = fmt.Errorf("materialized path %q is not absolute", file)
	}
	if err == nil {
		var size *int64
		// Stat the provider's temporary file, never recall the placeholder or
		// guess receipt size from a local file an application may already edit.
		if info, statErr := os.Stat(file); statErr == nil && info.Mode().IsRegular() {
			n := info.Size()
			size = &n
		}
		bridge.fetchMu.Lock()
		if bridge.revisions == nil {
			bridge.revisions = map[string]anchorFetched{}
		}
		bridge.revisions[request.id] = anchorFetched{identity: request.identity, revision: revision, size: size}
		bridge.fetchMu.Unlock()
	}
	bridge.answer(request.id, file, err)
	bridge.trace.event("answer_queued", "not_a_windows_receipt", request.id)
}

// Requester names are a conservative scheduling hint, not a security boundary
// or evidence of a user gesture. Unknown requesters, Search and thumbnail hosts
// keep normal admission; they are not denied hydration by this classification.
func anchorDemandFetch(process string, approved anchorApproval) bool {
	if approved.count > 0 || len(process) > 32768 || strings.ContainsAny(process, "\x00\r\n\t") {
		return false
	}
	// CF_PROCESS_INFO.ImagePath uses NT volume paths, e.g.
	// \Device\HarddiskVolume3\...\okular.exe, not necessarily a DOS drive.
	// This is lexical classification only: never open or resolve that image.
	image := strings.ToLower(strings.ReplaceAll(process, "\\", "/"))
	nt := strings.HasPrefix(image, "/device/") && strings.IndexByte(strings.TrimPrefix(image, "/device/"), '/') > 0
	if !filepath.IsAbs(process) && !nt {
		return false
	}
	name := image[strings.LastIndexByte(image, '/')+1:]
	if strings.HasPrefix(name, "search") || !strings.HasSuffix(name, ".exe") {
		return false
	}
	switch name {
	case "filees-cfapi.exe", "filees.exe", "filees-gui.exe", "filees-gui-wails.exe", "dllhost.exe", "svchost.exe", "system":
		return false
	}
	return true
}

// hydrated: the file is whole on disk. Adopt it at the revision it was read
// at, then ask the helper to turn the placeholder into an ordinary file.
func (bridge *anchorBridge) hydrated(ctx context.Context, id string) {
	bridge.fetchMu.Lock()
	fetched, ok := bridge.revisions[id]
	if !ok || bridge.adopt == nil {
		delete(bridge.revisions, id)
		bridge.fetchMu.Unlock()
		return
	}
	if _, active := bridge.adopting[fetched.identity]; active {
		bridge.adopting[fetched.identity] = true
		delete(bridge.revisions, id)
		bridge.fetchMu.Unlock()
		return
	}
	if bridge.adopting == nil {
		bridge.adopting = make(map[string]bool)
	}
	bridge.adopting[fetched.identity] = false
	bridge.fetchMu.Unlock()
	owned := true
	defer func() {
		if !owned {
			return
		}
		bridge.fetchMu.Lock()
		delete(bridge.adopting, fetched.identity)
		bridge.fetchMu.Unlock()
	}()
	for bridge.readyToAdopt != nil {
		ready, err := bridge.readyToAdopt(ctx, fetched.identity, fetched.size)
		if err != nil || !ready {
			if err != nil {
				bridge.log.Warnf("explorer anchor: checking hydration of %s: %v", fetched.identity, err)
			}
			bridge.fetchMu.Lock()
			if err == nil && bridge.adopting[fetched.identity] {
				bridge.adopting[fetched.identity] = false
				bridge.fetchMu.Unlock()
				continue // do not lose the final range while checking an earlier one
			}
			delete(bridge.revisions, id)
			delete(bridge.adopting, fetched.identity)
			owned = false
			bridge.fetchMu.Unlock()
			return
		}
		break
	}
	if err := bridge.adopt(ctx, fetched.identity, fetched.revision); err != nil {
		// The file stays a hydrated placeholder: readable, not yet part of the
		// copy. The next open of it is served from disk without asking.
		bridge.log.Warnf("explorer anchor: adopting %s at r%d: %v", fetched.identity, fetched.revision, err)
		bridge.fetchMu.Lock()
		delete(bridge.revisions, id)
		bridge.fetchMu.Unlock()
		return
	}
	if bridge.received != nil {
		bridge.received(fetched.identity, fetched.revision, fetched.size)
	}
	if bridge.retainLocal {
		bridge.fetchMu.Lock()
		delete(bridge.revisions, id)
		bridge.fetchMu.Unlock()
		return // Observer verifies SVN + unchanged bytes before changing Shell.
	}
	bridge.sendRevert(id, fetched.identity)
}

// Only the observer calls this, one bounded command at a time. Waiting does
// not block stdout draining, hydration or cancellation; replies are retired
// on completion/timeout instead of becoming a per-path lifetime cache.
func (bridge *anchorBridge) setLocalState(ctx context.Context, rel, usn string, clean bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := cleanAnchorIdentity(rel); !ok || strings.ContainsAny(rel, "\t\r\n") {
		return errors.New("invalid local state path")
	}
	if token, err := strconv.ParseInt(usn, 10, 64); err != nil || token <= 0 {
		return errors.New("invalid local state token")
	}
	flag := "0"
	if clean {
		flag = "1"
	}
	return bridge.connectedCommand(ctx, "state-set", "state-set", rel, usn, flag)
}

// These commands must run on the provider which owns the connected root.
// Separate one-shot CFAPI processes cannot safely prepare/restore its file.
// A matching command ID with the wrong reply type is not an acknowledgement.
func (bridge *anchorBridge) prepareRelease(ctx context.Context, rel, usn, binding string, size int64, digest string) error {
	if _, ok := cleanAnchorIdentity(rel); !ok || strings.ContainsAny(rel, "\t\r\n") {
		return errors.New("invalid release path")
	}
	if token, err := strconv.ParseInt(usn, 10, 64); err != nil || token <= 0 {
		return errors.New("invalid release token")
	}
	parts := strings.Split(binding, ":")
	if len(parts) != 2 {
		return errors.New("invalid release source identity")
	}
	if _, err := strconv.ParseUint(parts[0], 10, 32); err != nil {
		return errors.New("invalid release volume")
	}
	if id, err := strconv.ParseUint(parts[1], 10, 64); err != nil || id == 0 {
		return errors.New("invalid release file identity")
	}
	if size < 0 || len(digest) != 64 || strings.Trim(digest, "0123456789abcdef") != "" {
		return errors.New("invalid release byte proof")
	}
	return bridge.connectedCommand(ctx, "prepare-release-verified", "release-prepared", rel, usn, binding, strconv.FormatInt(size, 10), digest)
}

func (bridge *anchorBridge) restoreRelease(ctx context.Context, rel string, size int64) error {
	if _, ok := cleanAnchorIdentity(rel); !ok || strings.ContainsAny(rel, "\t\r\n") || size < 0 {
		return errors.New("invalid release restoration")
	}
	return bridge.connectedCommand(ctx, "restore-release", "release-restored", rel, strconv.FormatInt(size, 10))
}

func (bridge *anchorBridge) restoreReleasePinned(ctx context.Context, rel string, revision, size int64) error {
	identity, err := anchorRemoteIdentity(rel, revision, size)
	if err != nil {
		return err
	}
	return bridge.connectedCommand(ctx, "restore-release", "release-restored", rel, strconv.FormatInt(size, 10), identity)
}

// Caller retains the WC guard through the ACK or through process exit. A
// timeout/cancel reaps the actual provider before a second writer may enter.
func (bridge *anchorBridge) connectedCommand(ctx context.Context, command, prefix string, args ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	bridge.stateMu.Lock()
	bridge.stateID++
	id := "state-" + strconv.FormatUint(bridge.stateID, 10)
	if bridge.stateWait == nil {
		bridge.stateWait = map[string]anchorCommandWait{}
	}
	reply := make(chan string, 1)
	bridge.stateWait[id] = anchorCommandWait{prefix: prefix, reply: reply}
	bridge.stateMu.Unlock()
	defer func() { bridge.stateMu.Lock(); delete(bridge.stateWait, id); bridge.stateMu.Unlock() }()
	bridge.queueMu.Lock()
	if bridge.closed || bridge.ready == nil {
		bridge.queueMu.Unlock()
		return errAnchorHelperGone
	}
	bridge.queued = append(bridge.queued, command+"\t"+id+"\t"+strings.Join(args, "\t"))
	bridge.ready.Signal()
	bridge.queueMu.Unlock()
	bridge.trace.event("command_queued", command, id)
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	select {
	case hr := <-reply:
		bridge.trace.event("command_ack", hr, id)
		if hr != hresultOK {
			return fmt.Errorf("connected provider %s refused: %s", command, hr)
		}
		return nil
	case <-ctx.Done():
		bridge.trace.event("command_canceled", command, id)
		// The connected command may already be executing. Cancellation is
		// not an ACK: reap its process before allowing another WC writer in.
		if bridge.stopStateWriter != nil {
			bridge.stopStateWriter()
		}
		return ctx.Err()
	case <-deadline.C:
		bridge.trace.event("command_timeout", command, id)
		if bridge.stopStateWriter != nil {
			bridge.stopStateWriter()
		}
		return errors.New("local Shell state response timed out")
	}
}

func (bridge *anchorBridge) sendRevert(id, identity string) {
	rel, _, _, ok := parseAnchorRemoteIdentity(identity)
	if !ok {
		return
	}
	path := filepath.Join(bridge.root, filepath.FromSlash(rel))
	bridge.enqueue("revert\t" + id + "\t" + path)
}

// reverted: done, or the file is held by an application - ask again later,
// for as long as a person plausibly keeps a drawing open, then give up
// quietly. A placeholder left hydrated is still readable and still ours.
func (bridge *anchorBridge) reverted(ctx context.Context, id, hresult string) {
	bridge.fetchMu.Lock()
	fetched, ok := bridge.revisions[id]
	done := hresult == hresultOK || hresult == hresultNotACloudFile
	if ok && (done || fetched.reverts >= anchorRevertAttempts) {
		delete(bridge.revisions, id)
	} else if ok {
		fetched.reverts++
		bridge.revisions[id] = fetched
	}
	bridge.fetchMu.Unlock()
	if !ok || done {
		return
	}
	if fetched.reverts >= anchorRevertAttempts {
		bridge.log.Warnf("explorer anchor: %s stays a placeholder (%s)", fetched.identity, hresult)
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(bridge.revertRetry):
		bridge.sendRevert(id, fetched.identity)
	}
}

// answer queues the reply to one fetch. A reason with a tab or a newline in
// it would split into fields the helper reads as another answer, so it is
// flattened here rather than trusted.
func (bridge *anchorBridge) answer(id, local string, failure error) {
	if id == "" {
		return
	}
	line := "ok\t" + id + "\t" + local
	if failure != nil {
		bridge.log.Warnf("explorer anchor fetch %s: %v", id, failure)
		line = "err\t" + id + "\t" + strings.ReplaceAll(strings.ReplaceAll(failure.Error(), "\t", " "), "\n", " ")
	}
	bridge.enqueue(line)
}

func (bridge *anchorBridge) enqueue(line string) {
	bridge.queueMu.Lock()
	defer bridge.queueMu.Unlock()
	if bridge.closed {
		return
	}
	bridge.queued = append(bridge.queued, line)
	bridge.ready.Signal()
}

// writeAnswers is the only writer to the helper, so two lines never
// interleave into one it cannot read.
func (bridge *anchorBridge) writeAnswers(writer io.Writer) {
	for {
		bridge.queueMu.Lock()
		for len(bridge.queued) == 0 && !bridge.closed {
			bridge.ready.Wait()
		}
		if len(bridge.queued) == 0 {
			bridge.queueMu.Unlock()
			return
		}
		line := bridge.queued[0]
		bridge.queued = bridge.queued[1:]
		bridge.queueMu.Unlock()
		verb, rest, _ := strings.Cut(line, "\t")
		id, _, _ := strings.Cut(rest, "\t")
		isFetchReply := bridge.trace != nil && (verb == "ok" || verb == "err")
		isTreeCommand := bridge.trace != nil && verb == "tree-set"
		if isFetchReply || isTreeCommand {
			bridge.trace.event("pipe_write_begin", verb, id)
		}
		_, err := io.WriteString(writer, line+"\n")
		if isFetchReply || isTreeCommand {
			outcome := "ok"
			if err != nil {
				outcome = "error"
			}
			bridge.trace.event("pipe_write_end", outcome, id)
		}
		if err != nil {
			return
		}
	}
}

// anchorGuard stops one program from downloading a whole anchor: a scanner,
// an indexer or a search walking the folder opens every file, and here every
// open is a Subversion checkout. A person opening drawings asks for a few;
// past the limit within the window, that program is refused for the rest of
// the anchor's session. Refused means an error for the program, never an
// empty file. Explicit consent is scoped to this guard's provider session;
// only a decision on its current opaque refusal ID may admit a program.
type anchorGuard struct {
	limit  int
	window time.Duration
	log    talk.Logger

	mu       sync.Mutex
	recent   map[string][]anchorAsk
	refused  map[string]bool
	explicit map[string]anchorApproval // only the current daemon helper and one approved path
	allowed  map[string]bool
	blocks   map[string]contract.AnchorDownloadBlock
	changed  func() // never invoked while holding mu or waiting for GUI
}

type anchorAsk struct {
	identity string
	at       time.Time
}

type anchorApproval struct {
	count           int
	revision, bytes int64
}

func newAnchorGuard(log talk.Logger) *anchorGuard {
	return &anchorGuard{limit: 20, window: time.Minute, log: log}
}

func (guard *anchorGuard) allow(process, identity string, now time.Time) error {
	if guard == nil {
		return nil
	}
	if len(process) > 32768 || len(identity) > 32768 || strings.ContainsAny(process+identity, "\x00\r\n\t") {
		return errors.New("invalid automatic download identity")
	}
	if process == "" {
		process = "?"
	}
	program := filepath.Base(process)
	process = strings.ToLower(filepath.Clean(process))
	guard.mu.Lock()
	changed := false
	defer func() {
		guard.mu.Unlock()
		if changed && guard.changed != nil {
			guard.changed()
		}
	}()
	if guard.explicit[anchorExplicitKey(process, identity)].count > 0 {
		return nil
	}
	if guard.allowed[process] {
		return nil
	}
	if guard.recent == nil {
		guard.recent, guard.refused = map[string][]anchorAsk{}, map[string]bool{}
	}
	if guard.refused[process] {
		return fmt.Errorf("%s may not download from this anchor (too many files at once)", filepath.Base(process))
	}
	if _, exists := guard.recent[process]; !exists && len(guard.recent) >= 64 {
		return errors.New("too many different programs requesting this anchor; automatic download refused")
	}
	kept := guard.recent[process][:0]
	distinct := map[string]bool{identity: true}
	for _, ask := range guard.recent[process] {
		if now.Sub(ask.at) < guard.window && ask.identity != identity {
			kept = append(kept, ask)
			distinct[ask.identity] = true
		}
	}
	guard.recent[process] = append(kept, anchorAsk{identity: identity, at: now})
	if len(distinct) > guard.limit {
		guard.refused[process] = true
		guard.recent[process] = nil
		// Unknown requesters remain blocked: consent cannot identify them.
		if filepath.IsAbs(process) && !strings.ContainsAny(process, "\x00\r\n\t") {
			var token [16]byte
			if _, err := rand.Read(token[:]); err == nil {
				if guard.blocks == nil {
					guard.blocks = make(map[string]contract.AnchorDownloadBlock)
				}
				guard.blocks[process] = contract.AnchorDownloadBlock{ID: hex.EncodeToString(token[:]), Program: program, Files: len(distinct)}
				changed = true
			}
		}
		guard.log.Warnf("explorer anchor: %s asked for %d files within %s; refusing further downloads for it", process, len(distinct), guard.window)
		return fmt.Errorf("%s may not download from this anchor (too many files at once)", filepath.Base(process))
	}
	return nil
}

func anchorExplicitKey(process, identity string) string {
	if rel, _, _, ok := parseAnchorRemoteIdentity(identity); ok {
		identity = rel
	}
	return strings.ToLower(filepath.Clean(process)) + "\x00" + identity
}

func (guard *anchorGuard) authorize(process, identity string) func() {
	withdraw, _ := guard.authorizePinned(process, identity, 0, 0)
	return withdraw
}

func (guard *anchorGuard) approval(process, identity string) anchorApproval {
	if guard == nil {
		return anchorApproval{}
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	return guard.explicit[anchorExplicitKey(process, identity)]
}

func (guard *anchorGuard) authorizePinned(process, identity string, revision, bytes int64) (func(), error) {
	if guard == nil {
		return func() {}, errors.New("explicit download guard unavailable")
	}
	key := anchorExplicitKey(process, identity)
	guard.mu.Lock()
	if guard.explicit == nil {
		guard.explicit = make(map[string]anchorApproval)
	}
	approval := guard.explicit[key]
	if approval.count > 0 && (approval.revision != revision || approval.bytes != bytes) {
		guard.mu.Unlock()
		return func() {}, errors.New("another confirmed download is already in progress")
	}
	approval.count++
	approval.revision, approval.bytes = revision, bytes
	guard.explicit[key] = approval
	guard.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			guard.mu.Lock()
			defer guard.mu.Unlock()
			approval := guard.explicit[key]
			approval.count--
			guard.explicit[key] = approval
			if approval.count == 0 {
				delete(guard.explicit, key)
			}
		})
	}, nil
}
