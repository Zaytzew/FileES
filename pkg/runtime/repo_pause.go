package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"filees/internal/snapshotfile"
)

type pullPauseKey struct{}
type pullPause struct {
	repo    string
	stop    chan struct{}
	stopped bool
}

// Changes is a coalesced wakeup, not a work queue. Callers subscribe before
// reading Paused and re-subscribe after each wakeup; no goroutine is retained.
func (p *SyncPause) Changes() <-chan struct{} {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.changed == nil {
		p.changed = make(chan struct{})
	}
	return p.changed
}

func (p *SyncPause) notifyPauseLocked() {
	if p.changed != nil {
		close(p.changed)
	}
	p.changed = make(chan struct{})
}

func (p *SyncPause) Paused(repo string) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.manual || p.repoPaused[repo]
}

// PullPauseSignal is a request to stop a read at the native transfer layer.
// It is deliberately NOT ctx cancellation: admitted commits, metadata recovery
// and receipt writes must never be killed by a user's pause.
func PullPauseSignal(ctx context.Context) <-chan struct{} {
	signal, _ := ctx.Value(pullPauseKey{}).(<-chan struct{})
	return signal
}

func (p *SyncPause) EnterPull(ctx context.Context, repo string) (context.Context, func(), error) {
	leave, err := p.Enter(ctx, repo, false)
	if err != nil {
		return ctx, nil, err
	}
	if p == nil {
		return ctx, leave, nil
	}
	op := &pullPause{repo: repo, stop: make(chan struct{})}
	p.mu.Lock()
	if p.pulls == nil {
		p.pulls = make(map[*pullPause]struct{})
	}
	p.pulls[op] = struct{}{}
	if p.manual || p.repoPaused[repo] {
		close(op.stop)
		op.stopped = true
	}
	p.mu.Unlock()
	var once sync.Once
	return context.WithValue(ctx, pullPauseKey{}, (<-chan struct{})(op.stop)), func() {
		once.Do(func() { p.mu.Lock(); delete(p.pulls, op); p.mu.Unlock(); leave() })
	}, nil
}

func (p *SyncPause) stopPullsLocked(repo string) {
	for op := range p.pulls {
		if !op.stopped && (repo == "" || op.repo == repo) {
			close(op.stop)
			op.stopped = true
		}
	}
}

func (p *SyncPause) RepoStatus(repo string) (paused, draining bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.repoPaused[repo], p.repoPaused[repo] && p.repoActive[repo] > 0
}

type repoPauseFile struct {
	Schema string          `json:"schema"`
	Paused map[string]bool `json:"paused"`
}

// LoadRepoPauses runs before any workers. Unreadable durable user intent is a
// startup error, not permission to silently resume every WC. An empty path
// explicitly selects ephemeral operation (unit tests/embedded callers).
func (p *SyncPause) LoadRepoPauses(path string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.repoActive) != 0 {
		return errors.New("cannot load pauses while workers are active")
	}
	var state repoPauseFile
	if path != "" {
		if !filepath.IsAbs(path) {
			return errors.New("pause store requires an absolute path")
		}
		raw, err := readRepoPauses(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil {
			if len(raw) > 1<<20 || json.Unmarshal(raw, &state) != nil || state.Schema != "filees.repo-pauses/v1" || state.Paused == nil {
				return errors.New("invalid persisted working-copy pauses")
			}
			for repo, paused := range state.Paused {
				if repo == "" || !paused {
					return errors.New("invalid paused working-copy identity")
				}
			}
		}
	}
	p.repoPausePath, p.repoPaused = path, state.Paused
	return nil
}

// Loading is startup-only under p.mu, before writers; cap allocation even for
// a damaged local file. Close the reader before any subsequent replacement.
func readRepoPauses(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, (1<<20)+1))
}

// SetRepo publishes durable intent before applying the in-memory gate. A
// failed resume write keeps the pause, and a failed pause write sends no ACK.
// The local runtime ID is stable across relocation, never a path derived from
// a status label. Global resume cannot remove these independent intents.
func (p *SyncPause) SetRepo(repo string, paused bool) error {
	if repo == "" {
		return errors.New("working-copy identity is required")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.repoPaused[repo] == paused {
		return nil
	}
	next := make(map[string]bool, len(p.repoPaused)+1)
	for id := range p.repoPaused {
		next[id] = true
	}
	if paused {
		next[repo] = true
	} else {
		delete(next, repo)
	}
	if p.repoPausePath != "" {
		raw, err := json.Marshal(repoPauseFile{"filees.repo-pauses/v1", next})
		if err != nil {
			return err
		}
		if len(raw) > 1<<20 {
			return errors.New("working-copy pause store exceeds limit")
		}
		dir := filepath.Dir(p.repoPausePath)
		if err = os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		tmp, err := os.CreateTemp(dir, ".repo-pauses-*")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		_, err = tmp.Write(raw)
		if err == nil {
			err = tmp.Sync()
		}
		err = errors.Join(err, tmp.Close())
		if err == nil {
			err = snapshotfile.Replace(tmp.Name(), p.repoPausePath)
		}
		if err != nil {
			return fmt.Errorf("persist working-copy pause: %w", err)
		}
	}
	p.repoPaused = next
	p.notifyPauseLocked()
	if paused {
		p.stopPullsLocked(repo)
	}
	return nil
}
