package client

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	workruntime "filees/pkg/runtime"
	"github.com/google/uuid"
)

var ErrPullPaused = errors.New("pull paused; resume requires working-copy reconciliation")

func pullVerb(verb string) bool {
	return verb == "update" || verb == "checkout" || verb == "fetch-file"
}

// nativePullMailbox never cancels an admitted commit. Give libsvn a cooperative
// cancellation hint first; if it is blocked inside network I/O, the existing
// process-tree owner stops it after a bounded grace. No partial result is ACKed.
func nativePullMailbox(ctx context.Context, signal <-chan struct{}, cancel context.CancelFunc) (env []string, finish func(), requested *atomic.Bool, forced *atomic.Bool, err error) {
	requested, forced = &atomic.Bool{}, &atomic.Bool{}
	if signal == nil {
		return nil, func() {}, requested, forced, nil
	}
	select {
	case <-signal:
		return nil, nil, requested, forced, ErrPullPaused
	default:
	}
	f, err := os.CreateTemp("", "filees-pull-pause-*")
	if err != nil {
		return nil, nil, requested, forced, err
	}
	token := uuid.NewString()
	if _, err = f.WriteString("0" + token); err == nil {
		err = f.Sync()
	}
	if err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, nil, requested, forced, err
	}
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-done:
			return
		case <-ctx.Done():
			return
		case <-signal:
		}
		requested.Store(true)
		if _, writeErr := f.WriteAt([]byte("1"), 0); writeErr == nil {
			_ = f.Sync()
		}
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-ctx.Done():
		case <-timer.C:
			forced.Store(true)
			cancel()
		}
	}()
	var once sync.Once
	return []string{"FILEES_SVN_PULL_PAUSE=" + f.Name(), "FILEES_SVN_PULL_TOKEN=" + token}, func() {
		once.Do(func() {
			close(done)
			<-stopped
			_ = f.Close()
			_ = os.Remove(f.Name())
		})
	}, requested, forced, nil
}

func withoutPullEnvironment(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(key, "FILEES_SVN_PULL_PAUSE") || strings.EqualFold(key, "FILEES_SVN_PULL_TOKEN") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func nativePullCancelled(raw []byte) bool {
	var result struct {
		OK     bool `json:"ok"`
		Errors []struct {
			Code int `json:"code"`
		} `json:"errors"`
	}
	if json.Unmarshal(raw, &result) != nil || result.OK {
		return false
	}
	for _, e := range result.Errors {
		if e.Code == 200015 {
			return true
		}
	}
	return false
}

func (c *execClient) pullSignal(ctx context.Context, verb string) (<-chan struct{}, error) {
	signal := workruntime.PullPauseSignal(ctx)
	if signal == nil || !pullVerb(verb) {
		return nil, nil
	}
	select {
	case <-signal:
		return nil, ErrPullPaused
	default:
	}
	if err := c.nativeRequireFeature(ctx, "pull_pause_v1"); err != nil {
		return nil, err
	}
	return signal, nil
}
