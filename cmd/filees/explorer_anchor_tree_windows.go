//go:build windows && !nocfapi

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"filees/pkg/client"
	"filees/pkg/commit"
	"filees/pkg/ipcserver"
	"filees/pkg/localrepo"
	"golang.org/x/sys/windows"
)

type anchorRemoteTree struct {
	Projection string              `json:"projection,omitempty"` // only the separate reprojection hint file
	Schema     string              `json:"schema"`
	Operation  string              `json:"operation"`
	URL        string              `json:"url"`
	Root       anchorReleaseFileID `json:"root"`
	Revision   int64               `json:"revision"`
	Nodes      []anchorRemoteNode  `json:"nodes"`
}

type anchorTreeChange struct {
	node     anchorRemoteNode
	previous string
	remove   bool
}
type anchorTreeRefresh struct {
	cache        anchorManifestCache
	readDelay    time.Duration
	reprojection string
	next         time.Time
	baseline     *anchorRemoteTree
	target       *anchorRemoteTree
	changes      []anchorTreeChange
	cursor       int
	planned      bool
	hints        *anchorRemoteTree
	waitStage    string
	waitAt       time.Time
}

func (r *anchorTreeRefresh) discard() {
	r.baseline, r.target, r.changes = nil, nil, nil
	r.hints = nil
	r.cursor, r.planned = 0, false
}

// No paths or document data in this bounded diagnostic. A pending result is
// merely a candidate: every local turn must reacquire and revalidate authority.
func (m *anchorManager) treeRefreshWaiting(record localrepo.Record, r *anchorTreeRefresh, stage string) {
	revision := int64(-1)
	if r.target != nil {
		revision = r.target.Revision
	}
	detail := fmt.Sprintf("Remote folder refresh: waiting at %s; revision=%d", stage, revision)
	if r.target == nil {
		m.noteTreeWait(record, detail)
	}
	if r.planned {
		detail += fmt.Sprintf("; completed=%d/%d", r.cursor, len(r.changes))
	}
	if r.planned || (r.target != nil && r.baseline != nil && r.target.Revision != r.baseline.Revision) || stage == "head-changed" || stage == "baseline-changed" {
		m.setTreeRuntimePending(record, detail)
	}
	if r.waitStage != stage || time.Since(r.waitAt) >= 15*time.Minute {
		m.log.Infof("remote tree waiting: repo=%s stage=%s revision=%d planned=%t completed=%d/%d", record.RepoID, stage, revision, r.planned, r.cursor, len(r.changes))
		r.waitStage, r.waitAt = stage, time.Now()
	}
}

func anchorTreePath(root string) string { return filepath.Join(root, ".filees", "anchor-tree.json") }

func guardAnchorSeedDirectory(root, parent string, create func() error) error {
	guards, err := guardAnchorReleaseDirectories(filepath.Join(root, filepath.FromSlash(parent)), root)
	if err != nil {
		return err
	}
	defer closeAnchorReleaseGuards(guards)
	return create()
}

func (m *anchorManager) noteReleasedRemote(ctx context.Context, record localrepo.Record, released anchorReleaseRecord) error {
	guards, err := guardAnchorReleaseDirectories(record.LocalPath, record.LocalPath)
	if err != nil {
		return err
	}
	defer closeAnchorReleaseGuards(guards)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(guards[len(guards)-1], &info); err != nil {
		return err
	}
	root := anchorReleaseID(info)
	tree, err := loadAnchorRemoteTree(record, root)
	if os.IsNotExist(err) {
		raw, readErr := os.ReadFile(anchorSeedPath(record.LocalPath))
		var seed anchorSeed
		if readErr != nil || len(raw) > 4096 || json.Unmarshal(raw, &seed) != nil || seed.Schema != anchorSeedSchema || seed.Revision <= 0 {
			return errors.New("restored tree seed unavailable")
		}
		tree = anchorRemoteTree{Schema: "filees.anchor-tree/v1", Operation: record.OperationID, URL: record.RepoURL, Root: root, Revision: seed.Revision}
		tree.Nodes, err = m.readRemoteTree(ctx, record, seed.Revision, true)
	}
	if err != nil {
		return err
	}
	id, err := anchorRemoteIdentity(released.Identity.Rel, released.Identity.Revision, released.Size)
	if err != nil {
		return err
	}
	node := anchorRemoteNode{client.HistoryTreeNode{Path: released.Identity.Rel, Kind: "file", Size: released.Size}, id}
	found := false
	for i := range tree.Nodes {
		if tree.Nodes[i].Path == node.Path {
			tree.Nodes[i], found = node, true
			break
		}
	}
	if !found {
		tree.Nodes = append(tree.Nodes, node)
	}
	if err := validateAnchorRemoteNodes(tree.Nodes); err != nil {
		return err
	}
	return saveAnchorRemoteTree(record, tree)
}

func (m *anchorManager) readRemoteTree(ctx context.Context, record localrepo.Record, revision int64, legacy bool) ([]anchorRemoteNode, error) {
	svn, err := m.svn(record.ServerID)
	if err != nil {
		return nil, err
	}
	reader, ok := svn.(anchorTreeReader)
	if !ok {
		return nil, errors.New("remote tree reader unavailable")
	}
	dir, err := os.MkdirTemp("", "filees-remote-tree-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	plan := filepath.Join(dir, "tree.jsonl")
	if _, err = reader.HistoryListTree(ctx, record.RepoURL, revision, plan); err != nil {
		return nil, err
	}
	var nodes []anchorRemoteNode
	pathBytes := 0
	err = client.EachHistoryTreeNode(plan, func(node client.HistoryTreeNode) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		pathBytes += len(node.Path)
		if err := checkAnchorTreeBudget(len(nodes)+1, pathBytes); err != nil {
			return err
		}
		size := node.Size
		if node.Kind == "dir" {
			size = 0
		}
		id, err := anchorRemoteIdentity(node.Path, revision, size)
		if err != nil {
			return err
		}
		if legacy {
			id = node.Path
		}
		nodes = append(nodes, anchorRemoteNode{node, id})
		return nil
	})
	if err == nil {
		err = validateAnchorRemoteNodes(nodes)
	}
	return nodes, err
}

func loadAnchorRemoteTree(record localrepo.Record, root anchorReleaseFileID) (anchorRemoteTree, error) {
	return loadAnchorRemoteTreeAt(record, root, anchorTreePath(record.LocalPath))
}

func loadAnchorRemoteTreeAt(record localrepo.Record, root anchorReleaseFileID, path string) (anchorRemoteTree, error) {
	return readAnchorManifest(record, root, path, nil)
}

// Single observer, scoped to the live connection. Never trust mtime/size:
// re-open under the original no-reparse/no-write/no-delete guard and compare
// the exact bytes before reusing a decoded immutable baseline.
type anchorManifestCache struct {
	sum     [sha256.Size]byte
	tree    anchorRemoteTree
	index   *anchorDirectoryIndex
	pool    *anchorManifestBudget
	charged uint32 // serialized bytes, not estimated heap size
}

const anchorSmallManifest = 2 << 20
const anchorLargeManifest = 8 << 20

type anchorManifestBudget struct {
	mu          sync.Mutex
	used, limit uint32
}

var largeAnchorManifests = anchorManifestBudget{limit: 16 << 20}

// Each cache is owned by one observer. Only accounting is shared; no file
// I/O, decoding or validation takes place under the budget lock.
func (c *anchorManifestCache) admit(size uint32) bool {
	charge := size
	if size <= anchorSmallManifest {
		charge = 0
	}
	if charge == 0 && c.charged == 0 {
		return true
	}
	if c.pool == nil {
		return false
	}
	c.pool.mu.Lock()
	defer c.pool.mu.Unlock()
	available := c.pool.limit - (c.pool.used - c.charged)
	ok := size <= anchorLargeManifest && charge <= available
	if !ok {
		charge = 0
	}
	c.pool.used = c.pool.used - c.charged + charge
	c.charged = charge
	return ok
}

func (c *anchorManifestCache) clear() {
	c.tree, c.index, c.sum = anchorRemoteTree{}, nil, [sha256.Size]byte{}
	c.admit(0)
}

func readAnchorManifest(record localrepo.Record, root anchorReleaseFileID, path string, cache *anchorManifestCache) (anchorRemoteTree, error) {
	tree, err := readAnchorManifestGuarded(record, root, path, cache)
	if err != nil && cache != nil {
		cache.clear()
	}
	return tree, err
}

func readAnchorManifestGuarded(record localrepo.Record, root anchorReleaseFileID, path string, cache *anchorManifestCache) (anchorRemoteTree, error) {
	// Missing/null revision is unknown, not SVN's legitimate empty revision 0.
	tree := anchorRemoteTree{Revision: -1}
	file, info, err := openAnchorReleaseFile(path, false)
	if err != nil {
		return tree, err
	}
	defer file.Close()
	if info.FileSizeHigh != 0 || info.FileSizeLow > anchorTreeMetadataBytes {
		return tree, errors.New("remote tree metadata exceeds limit")
	}
	var sum [sha256.Size]byte
	if cache != nil && cache.admit(info.FileSizeLow) {
		h := sha256.New()
		if _, err = io.Copy(h, file); err != nil {
			return tree, err
		}
		h.Sum(sum[:0])
		if cache.tree.Schema != "" && cache.sum == sum && cache.tree.Root == root &&
			cache.tree.Operation == record.OperationID && cache.tree.URL == record.RepoURL {
			return cache.tree, nil
		}
		if _, err = file.Seek(0, io.SeekStart); err != nil {
			return tree, err
		}
	} else if cache != nil {
		cache.clear()
		cache = nil
	}
	decoder := json.NewDecoder(io.LimitReader(file, anchorTreeMetadataBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&tree); err != nil {
		return tree, err
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return tree, errors.New("trailing remote tree data")
	}
	if tree.Schema != "filees.anchor-tree/v1" || tree.Operation != record.OperationID || tree.URL != record.RepoURL || tree.Root != root || tree.Revision < 0 || (tree.Revision == 0 && len(tree.Nodes) != 0) {
		return tree, errors.New("remote tree binding changed")
	}
	err = validateAnchorRemoteNodes(tree.Nodes)
	if err == nil && cache != nil {
		cache.sum, cache.tree, cache.index = sum, tree, nil
	}
	return tree, err
}

func saveAnchorRemoteTree(record localrepo.Record, tree anchorRemoteTree) error {
	return saveAnchorRemoteTreeAt(record, tree, anchorTreePath(record.LocalPath))
}

func saveAnchorRemoteTreeAt(record localrepo.Record, tree anchorRemoteTree, path string) error {
	guards, err := guardAnchorReleaseDirectories(filepath.Join(record.LocalPath, ".filees"), record.LocalPath)
	if err != nil {
		return err
	}
	defer closeAnchorReleaseGuards(guards)
	raw, err := json.Marshal(tree)
	if err != nil || len(raw) > anchorTreeMetadataBytes {
		return errors.New("remote tree encoding failed or too large")
	}
	file, err := os.CreateTemp(filepath.Join(record.LocalPath, ".filees"), ".anchor-tree-*")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	if _, err = file.Write(raw); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	from, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

// Deletes children before parents, then adds parents before children. A rename
// is a remote delete+create, never a move of an adopted/edited local document.
// The old manifest remains until the entire pass is acknowledged. Replay
// accepts the intended new identity, but never an arbitrary replacement.
func anchorTreeChanges(old, target []anchorRemoteNode) []anchorTreeChange {
	previous, wanted := map[string]anchorRemoteNode{}, map[string]anchorRemoteNode{}
	for _, node := range old {
		previous[node.Path] = node
	}
	for _, node := range target {
		wanted[node.Path] = node
	}
	var changes []anchorTreeChange
	for _, node := range old {
		next, exists := wanted[node.Path]
		if !exists || next.Kind != node.Kind {
			changes = append(changes, anchorTreeChange{node, node.Identity, true})
		}
	}
	sort.Slice(changes, func(i, j int) bool { return anchorWalkBefore(changes[j].node.Path, changes[i].node.Path) })
	adds := make([]anchorTreeChange, 0, len(target))
	for _, node := range target {
		old := previous[node.Path]
		if old.Identity == node.Identity && old.Kind == node.Kind && old.Size == node.Size {
			continue
		}
		adds = append(adds, anchorTreeChange{node, old.Identity, false})
	}
	sort.Slice(adds, func(i, j int) bool { return anchorWalkBefore(adds[i].node.Path, adds[j].node.Path) })
	return append(changes, adds...)
}

// The existing observer owns a bounded metadata-only remote pass. No new
// worker and no per-GUI-poll network listing. Errors back off for a minute;
// pending release, lifecycle and WC writers retain their existing fences.
func (m *anchorManager) refreshRemoteTree(ctx context.Context, record localrepo.Record, bridge *anchorBridge, refresh *anchorTreeRefresh) {
	if refresh.target == nil && time.Now().Before(refresh.next) {
		return
	}
	turn, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var old, target anchorRemoteTree
	var err error
	complete := false
	stage := "read"
	defer func() {
		if err != nil && ctx.Err() == nil && !anchorTreeRefreshBusy(err) {
			m.setTreeRuntimeError(record, fmt.Errorf("%s: %w", stage, err))
		} else if complete {
			m.noteTreeWait(record, "")
			m.setTreeRuntimeError(record, nil)
			if refresh.waitStage != "" {
				m.log.Debugf("remote tree wait cleared: repo=%s previous=%s", record.RepoID, refresh.waitStage)
				refresh.waitStage = ""
			}
		}
	}()
	if refresh.target == nil {
		old, target, err = m.readAnchorTreeRefresh(turn, record, &refresh.cache)
		if !anchorTreeRefreshBusy(err) {
			refresh.readDelay = 0
			refresh.next = time.Now().Add(time.Minute)
		}
		if err != nil {
			if anchorTreeRefreshBusy(err) {
				refresh.readDelay = min(time.Minute, max(3*time.Second, 2*refresh.readDelay))
				refresh.next = time.Now().Add(refresh.readDelay)
				m.treeRefreshWaiting(record, refresh, anchorTreeWaitReason(err))
			}
			return
		}
		// Retain the successfully fetched result BEFORE reacquiring intent.
		// Busy local work must not force another network listing a minute later.
		refresh.baseline, refresh.target = &old, &target
	}
	stage = "intent"
	root, unlock, err := m.lockAnchorTreeRefresh(record)
	if err != nil {
		if anchorTreeRefreshBusy(err) {
			m.treeRefreshWaiting(record, refresh, stage)
		}
		return
	}
	defer unlock()
	if turn.Err() != nil {
		err = turn.Err()
		return
	}
	stage = "revalidate"
	if refresh.baseline == nil {
		refresh.discard()
		err = errors.New("remote tree candidate lacks a bound baseline")
		return
	}
	revision, observationErr := m.observedTreeRevision(turn, record)
	if observationErr != nil {
		err = observationErr
		if anchorTreeRefreshBusy(err) {
			m.treeRefreshWaiting(record, refresh, "observation")
		}
		return
	}
	if revision != refresh.target.Revision {
		refresh.discard()
		refresh.next = time.Time{}
		m.treeRefreshWaiting(record, refresh, "head-changed")
		return
	}
	if refresh.target != nil && refresh.baseline != nil {
		current, loadErr := readAnchorManifest(record, root, anchorTreePath(record.LocalPath), &refresh.cache)
		if loadErr != nil || !reflect.DeepEqual(current, *refresh.baseline) {
			err = loadErr
			refresh.discard()
			refresh.next = time.Time{}
			if err == nil {
				m.treeRefreshWaiting(record, refresh, "baseline-changed")
			}
			return
		}
	}
	hints, hintErr := loadAnchorRemoteTreeAt(record, root, anchorReprojectionPath(record.LocalPath))
	if hintErr != nil && !os.IsNotExist(hintErr) {
		err = hintErr
		return
	}
	if refresh.planned && (refresh.hints == nil || !reflect.DeepEqual(*refresh.hints, hints)) {
		// Another receipted native operation may add hints while this pass
		// yielded. Replay the bound plan, rather than acknowledge unseen hints.
		refresh.planned = false
		refresh.cursor = 0
		m.treeRefreshWaiting(record, refresh, "hints-changed")
		return
	}
	if !refresh.planned {
		old, target = *refresh.baseline, *refresh.target
		refresh.reprojection = hints.Projection
		refresh.hints = &hints
		if reflect.DeepEqual(old, target) && len(hints.Nodes) == 0 && hints.Projection == "" {
			// Already persisted and revalidated under the root/lifecycle fence.
			// Do not rewrite an unchanged manifest on every observation.
			complete = true
			refresh.discard()
			refresh.next = time.Now().Add(time.Minute)
			return
		}
		// Hints only force a safe add/identity check through the existing
		// provider. They never authorize deletion or replacement of local data.
		baseline := anchorReprojectionBaseline(old.Nodes, target.Nodes, hints.Nodes)
		refresh.baseline = &old
		refresh.target, refresh.changes, refresh.cursor = &target, anchorTreeChanges(baseline, target.Nodes), 0
		refresh.planned = true
	}
	if refresh.target.Root != root {
		refresh.discard()
		refresh.next = time.Time{}
		return
	}
	end := min(refresh.cursor+64, len(refresh.changes))
	var paths []string
	for _, change := range refresh.changes[refresh.cursor:end] {
		paths = append(paths, change.node.Path)
	}
	repo := m.repos(record.ServerID, record.RepoID)
	if repo == nil {
		m.treeRefreshWaiting(record, refresh, "repository-runtime")
		return
	}
	apply := func(_ []client.StatusEntry) error {
		for refresh.cursor < end {
			change := refresh.changes[refresh.cursor]
			parent := filepath.Dir(filepath.Join(record.LocalPath, filepath.FromSlash(change.node.Path)))
			parents, err := guardAnchorReleaseDirectories(parent, record.LocalPath)
			if os.IsNotExist(err) && change.remove {
				refresh.cursor++
				continue
			}
			if err != nil {
				return err
			}
			kind, size, remove := "f", change.node.Size, "0"
			if change.node.Kind == "dir" {
				kind, size = "d", 0
			}
			if change.remove {
				remove = "1"
			}
			stage = "provider-ack"
			err = bridge.connectedCommand(turn, "tree-set", "tree-set", change.node.Path, kind,
				strconv.FormatInt(size, 10), change.previous, change.node.Identity, remove)
			closeAnchorReleaseGuards(parents)
			if err != nil {
				// Local bytes, foreign identity, or a nonempty deleted folder
				// remain. This is an intentional omission, not a destructive retry.
				if strings.HasSuffix(err.Error(), "0x00000001") || (change.remove && strings.HasSuffix(err.Error(), "0x80070091")) {
					refresh.cursor++
					continue
				}
				return err
			}
			refresh.cursor++
		}
		return nil
	}
	if len(paths) > 0 {
		stage = "local-status"
		err = repo.WithLocalStatus(turn, paths, apply)
	}
	if err != nil {
		if anchorTreeRefreshBusy(err) {
			// Active FETCH_DATA owns this object's identity until its receipt.
			// Keep the exact cursor/target for the next ordinary metadata turn;
			// do not skip it as a local obstruction, publish a receipt or relist.
			m.treeRefreshWaiting(record, refresh, stage)
			return
		}
		m.log.Warnf("remote tree refresh deferred: %v", err)
		err = fmt.Errorf("revision=%d completed=%d/%d: %w", refresh.target.Revision, refresh.cursor, len(refresh.changes), err)
		refresh.discard()
		refresh.next = time.Now().Add(time.Minute)
		return
	}
	if refresh.cursor == len(refresh.changes) {
		stage = "receipt"
		if err = saveAnchorRemoteTree(record, *refresh.target); err != nil {
			m.log.Warnf("remote tree receipt unavailable: %v", err)
		} else if refresh.reprojection != "" {
			// Intent admission still held: a new native callback cannot add a
			// hint between this confirmed projection and its retirement.
			hints, readErr := loadAnchorRemoteTreeAt(record, root, anchorReprojectionPath(record.LocalPath))
			if readErr != nil {
				err = readErr
			}
			if readErr == nil && hints.Projection == refresh.reprojection {
				hints.Nodes, hints.Projection = nil, ""
				if err = saveAnchorRemoteTreeAt(record, hints, anchorReprojectionPath(record.LocalPath)); err != nil {
					m.log.Warnf("remote reprojection receipt unavailable: %v", err)
				}
			}
		}
		refresh.discard()
		refresh.next = time.Now().Add(time.Minute)
		complete = err == nil
	} else {
		m.treeRefreshWaiting(record, refresh, "next-batch")
	}
}

func anchorTreeRefreshBusy(err error) bool {
	// The provider can connect before the ordinary SVN runtime is admitted
	// during startup. This is waiting for a writer, not failed remote metadata.
	return errors.Is(err, commit.ErrLocalStatusBusy) || errors.Is(err, ipcserver.ErrDepthUnavailable) || errors.Is(err, client.ErrNativeAdmissionDeferred) || errors.Is(err, errAnchorTreeObservationPending) || anchorProviderFetchBusy(err)
}

func anchorTreeWaitReason(err error) string {
	switch {
	case errors.Is(err, errAnchorTreeOffline):
		return "head-offline"
	case errors.Is(err, errAnchorTreeObservationPending):
		return "head-unknown"
	case errors.Is(err, ipcserver.ErrDepthUnavailable):
		return "attachment-admission"
	case errors.Is(err, client.ErrNativeAdmissionDeferred):
		return "native-read-admission"
	case anchorProviderFetchBusy(err):
		return "provider-fetch"
	case errors.Is(err, errAnchorTreeMutation):
		return "pending-local-mutation"
	case errors.Is(err, errAnchorObserverYield):
		return "interactive-operation-queued"
	case errors.Is(err, errAnchorObserverRecovery):
		return "recovery-queued"
	default:
		return "local-intent-admission"
	}
}

var errAnchorTreeObservationPending = errors.New("remote tree awaits ordinary HEAD observation")
var errAnchorTreeOffline = fmt.Errorf("offline: %w", errAnchorTreeObservationPending)
var errAnchorTreeMutation = fmt.Errorf("pending mutation: %w", commit.ErrLocalStatusBusy)

func anchorProviderFetchBusy(err error) bool {
	return err != nil && strings.HasSuffix(err.Error(), "0x800700aa")
}

// Never carry global intent (or handles that prevent moving the root) across
// Revision/listing. Reacquire and compare the exact baseline before effects.
func (m *anchorManager) readAnchorTreeRefresh(ctx context.Context, record localrepo.Record, caches ...*anchorManifestCache) (old, target anchorRemoteTree, err error) {
	root, leave, err := m.lockAnchorTreeRefresh(record)
	if err != nil {
		return old, target, err
	}
	var cache *anchorManifestCache
	if len(caches) != 0 {
		cache = caches[0]
	}
	// Do not deserialize a baseline just to discover there is no remote
	// observation. The real revision is read again outside intent below.
	if m.repos != nil {
		if repo := m.repos(record.ServerID, record.RepoID); repo != nil {
			_, online, known := repo.ObservedHeadRevision()
			if !online || !known {
				leave()
				if !online {
					return old, target, errAnchorTreeOffline
				}
				return old, target, errAnchorTreeObservationPending
			}
		}
	}
	old, err = readAnchorManifest(record, root, anchorTreePath(record.LocalPath), cache)
	var seedRaw []byte
	if os.IsNotExist(err) {
		seedRaw, err = os.ReadFile(anchorSeedPath(record.LocalPath))
		seed := anchorSeed{Revision: -1}
		if err == nil && (len(seedRaw) > 4096 || json.Unmarshal(seedRaw, &seed) != nil || seed.Schema != anchorSeedSchema || seed.Revision < 0 || (seed.Revision == 0 && (seed.Dirs != 0 || seed.Files != 0))) {
			err = errors.New("remote tree seed unavailable")
		}
		old = anchorRemoteTree{Schema: "filees.anchor-tree/v1", Operation: record.OperationID, URL: record.RepoURL, Root: root, Revision: seed.Revision}
	}
	leave()
	if err != nil {
		m.log.Warnf("remote tree metadata unavailable: %v", err)
		return old, target, err
	}
	revision, err := m.observedTreeRevision(ctx, record)
	if err != nil {
		return old, target, err
	}
	if revision < old.Revision {
		return old, target, errors.New("remote tree revision regressed")
	}
	if seedRaw != nil {
		old.Nodes, err = m.readRemoteTree(ctx, record, old.Revision, true)
		if err != nil {
			m.log.Warnf("remote tree metadata unavailable: %v", err)
			return old, target, err
		}
		currentRoot, done, lockErr := m.lockAnchorTreeRefresh(record)
		if lockErr != nil {
			return old, target, lockErr
		}
		// Publish only this unchanged seed's baseline. It is not a receipt
		// of physical placeholder updates or of a newer observed revision.
		_, treeErr := loadAnchorRemoteTree(record, currentRoot)
		currentSeed, seedErr := os.ReadFile(anchorSeedPath(record.LocalPath))
		if ctx.Err() != nil || currentRoot != root || !os.IsNotExist(treeErr) || seedErr != nil || string(currentSeed) != string(seedRaw) {
			err = errors.New("remote tree seed changed during listing")
		} else {
			err = saveAnchorRemoteTree(record, old)
		}
		done()
		if err != nil {
			return old, target, err
		}
	}
	target = old
	target.Revision = revision
	if revision == old.Revision && seedRaw == nil && anchorTreeCanonical(old) {
		return old, target, nil
	}
	target.Nodes, err = m.readRemoteTree(ctx, record, revision, false)
	return old, target, err
}

func (m *anchorManager) observedTreeRevision(ctx context.Context, record localrepo.Record) (int64, error) {
	var revision int64
	var repo *ipcserver.RepoState
	if m.repos != nil {
		repo = m.repos(record.ServerID, record.RepoID)
	}
	if repo != nil {
		// The ordinary poller owns HEAD acquisition. Never mistake the GUI's
		// fallback local revision for an observation of the server.
		var online, known bool
		revision, online, known = repo.ObservedHeadRevision()
		if !online {
			return 0, errAnchorTreeOffline
		}
		if !known {
			return 0, errAnchorTreeObservationPending
		}
	}
	if repo != nil {
		return revision, nil
	}
	// Standalone lifecycle fixtures without an admitted RepoState retain
	// the bounded reader path; a present but unknown runtime never falls back.
	svn, err := m.svn(record.ServerID)
	if err != nil {
		return 0, err
	}
	reader, ok := svn.(anchorTreeReader)
	if !ok {
		return 0, errors.New("remote tree reader unavailable")
	}
	return reader.Revision(ctx, record.RepoURL)
}

func anchorTreeCanonical(tree anchorRemoteTree) bool {
	for _, node := range tree.Nodes {
		size := node.Size
		if node.Kind == "dir" {
			// SVN's listing uses -1 for directories; readRemoteTree pins 0.
			size = 0
		}
		rel, revision, identitySize, ok := parseAnchorRemoteIdentity(node.Identity)
		// A locally released file may retain an older, explicitly pinned
		// identity within the persisted tree. It is not a legacy plain path.
		if !ok || rel != node.Path || revision <= 0 || revision > tree.Revision || identitySize != size {
			return false
		}
	}
	return true
}

func (m *anchorManager) lockAnchorTreeRefresh(record localrepo.Record) (anchorReleaseFileID, func(), error) {
	var root anchorReleaseFileID
	leave, err := m.enterObserverIntent()
	if err != nil {
		return root, nil, err
	}
	if err = m.currentReleaseRecord(record); err == nil && commit.HasPendingLocalMutation(record.LocalPath) {
		err = errAnchorTreeMutation
	}
	if err != nil {
		leave()
		return root, nil, err
	}
	guards, err := guardAnchorReleaseDirectories(record.LocalPath, record.LocalPath)
	if err != nil {
		leave()
		return root, nil, err
	}
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(guards[len(guards)-1], &info); err != nil {
		closeAnchorReleaseGuards(guards)
		leave()
		return root, nil, err
	}
	root = anchorReleaseID(info)
	return root, func() { closeAnchorReleaseGuards(guards); leave() }, nil
}

// Force an add only for paths still present in the bound target. Keep old
// entries absent from it so the normal provider pass can remove empty remote
// directories retained by SVN replay. Hints must not hide a remote deletion.
func anchorReprojectionBaseline(old, target, hints []anchorRemoteNode) []anchorRemoteNode {
	forced, wanted := make(map[string]bool, len(hints)), make(map[string]bool, len(target))
	for _, node := range hints {
		forced[node.Path] = true
	}
	for _, node := range target {
		wanted[node.Path] = true
	}
	baseline := make([]anchorRemoteNode, 0, len(old))
	for _, node := range old {
		if !forced[node.Path] || !wanted[node.Path] {
			baseline = append(baseline, node)
		}
	}
	return baseline
}
