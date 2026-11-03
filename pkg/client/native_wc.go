package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"filees/internal/nativeruntime"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
)

func (c *execClient) nativeRun(ctx context.Context, wc string, args ...string) (map[string]any, error) {
	if !filepath.IsAbs(c.nativeSVNPath) || !filepath.IsAbs(wc) {
		return nil, errors.New("native SVN: explicit absolute executable and WC required")
	}
	return c.nativeCommand(ctx, wc, min(c.timeout, 30*time.Second), args...)
}

// nativeCommand shares serialization and bounded receipts with WC-local calls.
// Remote operations retain the configured transfer timeout, not the 30s WC cap.
func (c *execClient) nativeCommand(ctx context.Context, dir string, timeout time.Duration, args ...string) (map[string]any, error) {
	return c.nativeCommandInput(ctx, dir, timeout, nil, args...)
}

func (c *execClient) nativeCommandInput(ctx context.Context, dir string, timeout time.Duration, input []byte, args ...string) (map[string]any, error) {
	defer c.mutationBarrier(args)()
	if !filepath.IsAbs(c.nativeSVNPath) || (dir != "" && !filepath.IsAbs(dir)) || len(args) == 0 {
		return nil, errors.New("native SVN: invalid executable, directory or command")
	}
	projectionToken := ""
	pullSignal, err := c.pullSignal(ctx, args[0])
	if err != nil {
		return nil, err
	}
	if runtime.GOOS == "windows" && c.projectionRemove != nil && (args[0] == "cleanup" || args[0] == "update") {
		if input != nil {
			return nil, errors.New("projection cannot share stdin with targets")
		}
		if err := c.nativeRequireFeature(ctx, "workqueue_projection_v1"); err != nil {
			return nil, err
		}
		projectionToken = uuid.NewString()
		// Flags must precede an optional -- path delimiter.
		args = append([]string{args[0], "--projection-replay", projectionToken}, args[1:]...)
	}
	if runtime.GOOS == "windows" {
		units := nativeArgumentUnits(c.nativeSVNPath)
		for _, arg := range args {
			units += nativeArgumentUnits(arg)
		}
		if units > 30000 {
			return nil, errors.New("native SVN: command exceeds Windows argument budget before execution")
		}
	}
	ctx = nativeTraceOperation(ctx, args[0])
	remote, _ := ctx.Value(nativeRemoteContextKey{}).(bool)
	clientWaitDone := nativeTraceSpan(ctx, "client_wait", remote)
	c.mu.Lock()
	clientWaitDone(nil)
	defer c.mu.Unlock()
	budgetWaitDone := nativeTraceSpan(ctx, "budget_wait", remote)
	releaseSlot, admissionErr := nativeProcesses.acquire(ctx, remote)
	budgetWaitDone(admissionErr)
	if admissionErr != nil {
		if errors.Is(admissionErr, context.DeadlineExceeded) {
			admissionErr = errors.Join(ErrNativeAdmissionDeferred, admissionErr)
		}
		return nil, fmt.Errorf("native SVN %s waiting for process slot: %w", args[0], admissionErr)
	}
	defer releaseSlot()
	parentCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	pullEnv, finishPull, pauseRequested, pauseForced, err := nativePullMailbox(ctx, pullSignal, cancel)
	if err != nil {
		return nil, err
	}
	defer finishPull()
	cmd := exec.CommandContext(ctx, c.nativeSVNPath, args...)
	cleanup := configureNativeProcess(cmd)
	defer cleanup()
	// A helper/descendant must not hold receipt pipes indefinitely after exit
	// or cancellation. Linux owns a process group; Windows C owns its SSH tree.
	// This is a final drain bound,
	// not a transfer timeout or evidence that a remote mutation was rolled back.
	cmd.WaitDelay = 2 * time.Second
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	releaseRuntime, pinErr := nativeruntime.PinCommand(cmd)
	if pinErr != nil {
		return nil, pinErr
	}
	defer releaseRuntime()
	cmd.Dir = nativeProcessDirectory(dir)
	cmd.Env = append(withoutPullEnvironment(svnProcessEnvironment(os.Environ(), c.sshCommand)), pullEnv...)
	stdout := nativeOutput{max: nativeListingLimit}
	stderr := nativeOutput{max: nativeReceiptLimit}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	var projection *projectionSplitter
	if projectionToken != "" {
		ack, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		defer ack.Close()
		projection = &projectionSplitter{ctx: ctx, root: dir, token: projectionToken, inner: &stdout, ack: ack, remove: c.projectionRemove, abort: cancel}
		cmd.Stdout = projection
	}
	var splitter *progressSplitter
	if report := commitProgressFrom(ctx); report != nil && slices.Contains(args, "--progress") {
		splitter = &progressSplitter{report: report, inner: &stderr}
		cmd.Stderr = splitter
	}
	processDone := nativeTraceSpan(ctx, "process", remote)
	err = cmd.Run()
	processDone(errors.Join(err, ctx.Err()))
	finishPull() // stop the grace timer when the helper is reaped, before decoding its result
	if projection != nil {
		err = errors.Join(err, projection.flush())
	}
	if splitter != nil {
		splitter.flush()
	}
	if err != nil || stdout.truncated || stderr.truncated {
		if parentCtx.Err() == nil && pauseRequested.Load() && ((pauseForced.Load() && errors.Is(ctx.Err(), context.Canceled)) || nativePullCancelled(stdout.buffer.Bytes())) {
			return nil, ErrPullPaused
		}
		// errors.Join keeps the deadline reachable by errors.Is: a killed
		// process reports only "signal: killed", and losing the difference
		// between a timeout and a refusal is how a retryable fault gets shown
		// as a permanent one.
		return nil, nativeFault(args[0], errors.Join(err, ctx.Err()),
			stdout.truncated || stderr.truncated, stdout.buffer.String(), stderr.buffer.String())
	}
	var result map[string]any
	if err := json.Unmarshal(stdout.buffer.Bytes(), &result); err != nil {
		return nil, fmt.Errorf("native SVN %q returned invalid JSON: %v\n%s", args[0], err, stdout.buffer.String())
	}
	if result["schema"] != nativeSchema || result["ok"] != true {
		return nil, nativeFault(args[0], nil, false, stdout.buffer.String(), stderr.buffer.String())
	}
	return result, nil
}

func nativeRelatives(root string, paths []string) ([]string, error) {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		rel := p
		if filepath.IsAbs(p) {
			var err error
			rel, err = filepath.Rel(root, p)
			if err != nil {
				return nil, err
			}
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			continue
		}
		if !validMovePath(rel) {
			return nil, fmt.Errorf("native SVN: invalid relative path %q", p)
		}
		out = append(out, rel)
	}
	return out, nil
}

func nativeBatches(paths []string) [][]string {
	if len(paths) == 0 {
		return nil
	}
	out := make([][]string, 0, (len(paths)+nativePathBatch-1)/nativePathBatch)
	for start := 0; start < len(paths); {
		end, units := start, 0
		for end < len(paths) && end-start < nativePathBatch {
			next := nativeArgumentUnits(paths[end])
			if end > start && units+next > 12000 {
				break
			}
			units += next
			end++
		}
		out = append(out, paths[start:end])
		start = end
	}
	return out
}

// Conservative upper bound after Windows quoting (including separators).
// Counting paths alone lets 512 long Unicode names overflow CreateProcess.
func nativeArgumentUnits(value string) int { return 2*len(utf16.Encode([]rune(value))) + 3 }

// Windows limits a child process's current directory to MAX_PATH even when
// file APIs accept long paths. The native protocol already carries absolute
// WC/output paths; keep those exact arguments and only shorten the process
// directory to the same volume root. Short directories/other platforms keep
// their existing behavior; no global Chdir, alias or path truncation.
func nativeProcessDirectory(dir string) string {
	if runtime.GOOS == "windows" && len(utf16.Encode([]rune(dir))) >= 260 {
		if volume := filepath.VolumeName(dir); volume != "" {
			return volume + string(filepath.Separator)
		}
	}
	return dir
}

func (c *execClient) nativeAdd(ctx context.Context, wc string, paths []string) (string, error) {
	rels, err := nativeRelatives(wc, paths)
	if err != nil {
		return "", err
	}
	for _, batch := range nativeBatches(rels) {
		args := append([]string{"add", "--wc", wc, "--"}, batch...)
		if _, err := c.nativeRun(ctx, wc, args...); err != nil {
			return "", err
		}
	}
	return "", nil
}

func (c *execClient) nativeDelete(ctx context.Context, wc string, paths []string) (string, error) {
	rels, err := nativeRelatives(wc, paths)
	if err != nil {
		return "", err
	}
	for _, batch := range nativeBatches(rels) {
		args := append([]string{"delete", "--wc", wc, "--"}, batch...)
		if _, err := c.nativeRun(ctx, wc, args...); err != nil {
			return "", err
		}
	}
	return "", nil
}

func appendNativeStatus(out []StatusEntry, raw map[string]any) []StatusEntry {
	entries, _ := raw["entries"].([]any)
	for _, item := range entries {
		row, _ := item.(map[string]any)
		path, _ := row["path"].(string)
		if path == "." {
			continue
		}
		conflicted, _ := row["conflicted"].(bool)
		out = append(out, StatusEntry{
			Path:       filepath.FromSlash(path),
			Item:       fmt.Sprint(row["item"]),
			Props:      fmt.Sprint(row["props"]),
			Conflicted: conflicted,
		})
	}
	return out
}

func (c *execClient) nativeStatus(ctx context.Context, wc string, paths []string) ([]StatusEntry, error) {
	rels, err := nativeRelatives(wc, paths)
	if err != nil {
		return nil, err
	}
	if len(rels) == 0 {
		raw, err := c.nativeRun(ctx, wc, "status", "--inspect-wc", wc, "--depth", "infinity")
		if err != nil {
			return nil, err
		}
		return appendNativeStatus(nil, raw), nil
	}
	var out []StatusEntry
	for _, batch := range nativeBatches(rels) {
		args := append([]string{"status", "--inspect-wc", wc, "--depth", "empty", "--"}, batch...)
		raw, err := c.nativeRun(ctx, wc, args...)
		if err != nil {
			return nil, err
		}
		out = appendNativeStatus(out, raw)
	}
	return out, nil
}

func (c *execClient) nativePropset(ctx context.Context, wc, name, value string, paths []string) (string, error) {
	rels, err := nativeRelatives(wc, paths)
	if err != nil {
		return "", err
	}
	for _, batch := range nativeBatches(rels) {
		args := append([]string{"propset", "--wc", wc, name, value, "--"}, batch...)
		if _, err := c.nativeRun(ctx, wc, args...); err != nil {
			return "", err
		}
	}
	return "", nil
}

func (c *execClient) nativePropdel(ctx context.Context, wc, name string, paths []string) (string, error) {
	rels, err := nativeRelatives(wc, paths)
	if err != nil {
		return "", err
	}
	for _, batch := range nativeBatches(rels) {
		args := append([]string{"propdel", "--wc", wc, name, "--"}, batch...)
		if _, err := c.nativeRun(ctx, wc, args...); err != nil {
			return "", err
		}
	}
	return "", nil
}

func (c *execClient) nativePropget(ctx context.Context, wc, name string, paths []string) (string, error) {
	rels, err := nativeRelatives(wc, paths)
	if err != nil {
		return "", err
	}
	var targets []any
	for _, batch := range nativeBatches(rels) {
		args := append([]string{"propget", "--wc", wc, name, "--"}, batch...)
		raw, err := c.nativeRun(ctx, wc, args...)
		if err != nil {
			return "", err
		}
		part, _ := raw["targets"].([]any)
		targets = append(targets, part...)
	}
	if len(targets) == 0 {
		return "", nil
	}
	first, _ := targets[0].(map[string]any)
	value, _ := first["value"].(string)
	return value, nil
}

func (c *execClient) nativeProplist(ctx context.Context, wc, name string) (map[string]bool, error) {
	raw, err := c.nativeRun(ctx, wc, "propget", "--wc", wc, name, "--recursive")
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	targets, _ := raw["targets"].([]any)
	for _, item := range targets {
		row, _ := item.(map[string]any)
		path, _ := row["path"].(string)
		if path != "" && path != "." {
			out[path] = true
		}
	}
	return out, nil
}

func (c *execClient) nativeCleanup(ctx context.Context, wc string) (string, error) {
	_, err := c.nativeRun(ctx, wc, "cleanup", "--wc", wc)
	return "", err
}

func (c *execClient) nativeRevert(ctx context.Context, wc string, paths []string) (string, error) {
	rels, err := nativeRelatives(wc, paths)
	if err != nil {
		return "", err
	}
	for _, batch := range nativeBatches(rels) {
		args := append([]string{"revert", "--wc", wc, "--"}, batch...)
		if _, err := c.nativeRun(ctx, wc, args...); err != nil {
			return "", err
		}
	}
	return "", nil
}

// ReleaseCommitWriter frees the helper's record of one commit that has been
// proven to have had no effect, so later commits are not refused with
// "unfinished native commit requires receipt recovery". Only that commit's
// record is released. A helper without the verb reports ErrUnsupported.
func (c *execClient) ReleaseCommitWriter(ctx context.Context, wc, commitID string) error {
	if !nativeWCOps(c) {
		return nil // the CLI path keeps no writer record
	}
	if err := c.nativeRequireFeature(ctx, "writer_release_v1"); err != nil {
		return errors.Join(errors.ErrUnsupported, err)
	}
	_, err := c.nativeRun(ctx, wc, "writer-release", "--wc", wc, "--commit-id", commitID)
	return err
}

func (c *execClient) nativeResolve(ctx context.Context, wc string, paths []string, accept string) (string, error) {
	rels, err := nativeRelatives(wc, paths)
	if err != nil {
		return "", err
	}
	for _, batch := range nativeBatches(rels) {
		args := append([]string{"resolve", "--wc", wc, "--accept", accept, "--"}, batch...)
		if _, err := c.nativeRun(ctx, wc, args...); err != nil {
			return "", err
		}
	}
	return "", nil
}

// InspectCommitWriter observes a quiescent native record without clearing it.
// CLI clients have no native fence; an old native helper must be upgraded.
func (c *execClient) InspectCommitWriter(ctx context.Context, wc string) (string, error) {
	if !nativeWCOps(c) {
		return "", nil
	}
	for attempt := 0; ; attempt++ {
		err := c.nativeRequireFeature(ctx, "writer_inspect_v1")
		if err == nil {
			break
		}
		// Old Linux installers briefly made the launch target non-executable.
		// Retry only the read-only capability probe, never writer-inspect or a
		// mutation. A persistent fault remains visible after this bounded grace.
		if attempt == 2 || !retryWriterProbeLaunch(err) {
			return "", err
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", errors.Join(err, ctx.Err())
		case <-timer.C:
		}
	}
	raw, err := c.nativeRun(ctx, wc, "writer-inspect", "--wc", wc)
	if err != nil {
		return "", err
	}
	id, ok := raw["commit_id"].(string)
	if !ok {
		return "", errors.New("native writer identity missing from receipt")
	}
	return id, nil
}

func retryWriterProbeLaunch(err error) bool {
	var fault *NativeFailure
	if runtime.GOOS != "linux" || !errors.As(err, &fault) || fault.Verb != "--version" ||
		len(fault.Entries) != 0 || fault.Truncated || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var exit *exec.ExitError
	return errors.Is(fault.Exit, os.ErrPermission) || (errors.As(fault.Exit, &exit) && exit.ExitCode() == 126)
}
