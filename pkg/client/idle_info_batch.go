package client

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// Rendezvous for concurrent polls only. No daemon-owned process, WC handle or
// receipt survives the call. Singletons keep the original single-root verb.
type idleInfoGroup struct {
	roots    []string
	contexts []context.Context
	done     chan struct{}
	timer    *time.Timer
	rows     []map[string]any
	err      error
	started  time.Time
}

var idleInfoQueue = struct {
	sync.Mutex
	groups map[string]*idleInfoGroup
}{groups: make(map[string]*idleInfoGroup)}

const idleInfoBudget = 500 * time.Millisecond

func (c *execClient) idleWriterInfo(ctx context.Context, wc string, batch bool) (map[string]any, error) {
	if batch && runtime.GOOS == "windows" && filepath.IsAbs(wc) && c.timeout >= time.Second {
		row, used, err := c.tryIdleInfoGroup(ctx, wc)
		if used || err != nil {
			return row, err
		}
	}
	return c.nativeRun(ctx, wc, "info", "--wc", wc, "--idle-writer")
}

func (c *execClient) tryIdleInfoGroup(ctx context.Context, wc string) (map[string]any, bool, error) {
	// Preserve serialization with every other command issued by this client
	// until the shared process has exited, including on cancellation.
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	key := c.nativeSVNPath
	idleInfoQueue.Lock()
	g := idleInfoQueue.groups[key]
	if g == nil {
		g = &idleInfoGroup{done: make(chan struct{})}
		idleInfoQueue.groups[key] = g
		g.timer = time.AfterFunc(12*time.Millisecond, func() { flushIdleInfoGroup(key, g) })
	}
	idx := len(g.roots)
	g.roots = append(g.roots, wc)
	g.contexts = append(g.contexts, ctx)
	full := len(g.roots) == 8
	if full {
		delete(idleInfoQueue.groups, key)
		g.timer.Stop()
	}
	idleInfoQueue.Unlock()
	if full {
		g.run(key)
	}
	<-g.done
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if g.err != nil || len(g.rows) == 0 || time.Since(g.started) >= idleInfoBudget {
		// A slow/failed shared transport never substitutes for inspection.
		return nil, false, nil
	}
	row := g.rows[idx]
	if row["ok"] != true {
		return nil, true, nativeFault("info", nil, false, nativeJSON(row), "")
	}
	return row, true, nil
}

func flushIdleInfoGroup(key string, g *idleInfoGroup) {
	idleInfoQueue.Lock()
	if idleInfoQueue.groups[key] != g {
		idleInfoQueue.Unlock()
		return // final arriving caller owns this group now
	}
	delete(idleInfoQueue.groups, key)
	idleInfoQueue.Unlock()
	g.run(key)
}

func (g *idleInfoGroup) run(exe string) {
	defer close(g.done)
	if len(g.roots) < 2 {
		return
	}
	g.started = time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), idleInfoBudget)
	defer cancel()
	for _, parent := range g.contexts {
		stop := context.AfterFunc(parent, cancel)
		defer stop()
		if parent.Err() != nil {
			return
		}
	}
	// No SSH environment or projection mailbox. The normal launcher still
	// pins the image, takes a global process slot and bounds both output pipes.
	reader := &execClient{nativeSVNPath: exe}
	raw, err := reader.nativeCommand(ctx, "", idleInfoBudget, append([]string{"idle-writer-batch", "--"}, g.roots...)...)
	if err == nil {
		g.rows, err = idleInfoRows(g.roots, raw)
	}
	g.err = err
}

func idleInfoRows(roots []string, raw map[string]any) ([]map[string]any, error) {
	values, ok := raw["rows"].([]any)
	if !ok || len(values) != len(roots) {
		return nil, errors.New("incomplete idle WC observations")
	}
	rows := make([]map[string]any, len(roots))
	for i, v := range values {
		row, _ := v.(map[string]any)
		name, _ := row["wc"].(string)
		info, _ := row["info"].(map[string]any)
		_, valid := info["ok"].(bool)
		if name != roots[i] || info["schema"] != nativeSchema || !valid {
			return nil, errors.New("unbound idle WC observation")
		}
		rows[i] = info
	}
	return rows, nil
}
