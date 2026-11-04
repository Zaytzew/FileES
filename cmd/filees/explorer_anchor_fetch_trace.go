//go:build !nocfapi

package main

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"filees/pkg/client"
	"filees/pkg/privatefile"
)

const fetchTraceSchema = "filees.cfapi-fetch-trace/v1"
const fetchTraceFileLimit = 2 << 20
const fetchTraceFiles = 4

// Only the worker touches disk. Both input channels are bounded and loss is
// explicit. Diagnostics cannot acquire a WC lock or grant a download.
type anchorFetchTrace struct {
	session              string
	secret               [32]byte
	events               chan fetchTraceRecord
	commands             chan client.NativeCommandTrace
	dropped              atomic.Uint64
	stopped              atomic.Bool
	done                 chan struct{}
	directory            string
	fileLimit, fileCount int
	warn                 func(error)
}

type fetchTraceRecord struct {
	Schema      string                     `json:"schema"`
	At          time.Time                  `json:"at"`
	Session     string                     `json:"session"`
	Source      string                     `json:"source"`
	Phase       string                     `json:"phase"`
	Connection  string                     `json:"connection,omitempty"`
	Token       string                     `json:"token,omitempty"`
	Root        string                     `json:"root_key,omitempty"`
	RepoID      string                     `json:"repo_id,omitempty"`
	File        string                     `json:"file_key,omitempty"`
	Program     string                     `json:"program,omitempty"`
	ProviderPID uint32                     `json:"provider_pid,omitempty"`
	ElapsedNS   int64                      `json:"elapsed_ns,omitempty"`
	Outcome     string                     `json:"outcome,omitempty"`
	Lost        uint64                     `json:"lost_total"`
	Version     string                     `json:"daemon_version,omitempty"`
	Native      *fetchNativeTrace          `json:"native,omitempty"`
	Command     *client.NativeCommandTrace `json:"command,omitempty"`
}

type fetchNativeTrace struct {
	Schema       string `json:"schema"`
	Phase        string `json:"phase"`
	ID           int    `json:"id"`
	Operation    string `json:"operation,omitempty"`
	AtMS         int64  `json:"at_ms"`
	ProviderPID  uint32 `json:"provider_pid"`
	CallbackTID  uint32 `json:"callback_tid"`
	RequesterPID uint32 `json:"requester_pid"`
	FileID       string `json:"file_id"`
	RequestKey   string `json:"request_key"`
	TransferKey  string `json:"transfer_key"`
	Flags        uint32 `json:"flags"`
	Offset       int64  `json:"offset"`
	Length       int64  `json:"length"`
	ElapsedMS    uint64 `json:"elapsed_ms"`
	HR           uint32 `json:"hr"`
}

type anchorFetchSession struct {
	trace       *anchorFetchTrace
	id, root    string
	pid         atomic.Uint32
	nativeReady atomic.Bool
}
type fetchRequestTrace struct {
	session              *anchorFetchSession
	token, file, program string
}
type fetchRequestTraceKey struct{}

func newAnchorFetchTrace(ctx context.Context, directory string, warn func(error)) *anchorFetchTrace {
	if !filepath.IsAbs(directory) {
		return nil
	}
	c := &anchorFetchTrace{directory: directory, events: make(chan fetchTraceRecord, 256), commands: make(chan client.NativeCommandTrace, 256), done: make(chan struct{}), fileLimit: fetchTraceFileLimit, fileCount: fetchTraceFiles, warn: warn}
	if _, err := rand.Read(c.secret[:]); err != nil {
		return nil
	}
	c.session = hex.EncodeToString(c.secret[:8])
	go c.run(ctx)
	return c
}

func (c *anchorFetchTrace) key(text string) string {
	h := hmac.New(sha256.New, c.secret[:])
	_, _ = io.WriteString(h, text)
	return hex.EncodeToString(h.Sum(nil)[:16])
}
func (c *anchorFetchTrace) emit(record fetchTraceRecord) {
	if c == nil {
		return
	}
	if c.stopped.Load() {
		c.dropped.Add(1)
		return
	}
	record.Schema, record.Session, record.Lost = fetchTraceSchema, c.session, c.dropped.Load()
	if record.At.IsZero() {
		record.At = time.Now().UTC()
	}
	select {
	case c.events <- record:
	default:
		c.dropped.Add(1)
	}
}
func (c *anchorFetchTrace) connection(root string, repoIDs ...string) *anchorFetchSession {
	if c == nil || c.stopped.Load() {
		return nil
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		c.dropped.Add(1)
		return nil
	}
	s := &anchorFetchSession{trace: c, id: hex.EncodeToString(id[:]), root: c.key(strings.ToLower(filepath.Clean(root)))}
	s.event("connection_begin", "native_not_yet_observed", "")
	if len(repoIDs) > 0 && len(repoIDs[0]) <= 64 && !strings.ContainsAny(repoIDs[0], "\\/\x00\r\n\t") {
		c.emit(fetchTraceRecord{Source: "daemon", Phase: "connection_repo", Connection: s.id, Root: s.root, RepoID: repoIDs[0]})
	}
	return s
}
func (s *anchorFetchSession) token(id string) string {
	if n, err := strconv.ParseUint(id, 10, 31); err == nil && n > 0 {
		return s.id + ":" + strconv.FormatUint(n, 10)
	}
	return s.id + ":" + s.trace.key(id)
}
func (s *anchorFetchSession) event(phase, outcome, id string) {
	if s == nil {
		return
	}
	r := fetchTraceRecord{Source: "daemon", Phase: phase, Connection: s.id, Root: s.root, ProviderPID: s.pid.Load(), Outcome: outcome}
	if id != "" {
		r.Token = s.token(id)
	}
	s.trace.emit(r)
}
func (s *anchorFetchSession) request(ctx context.Context, request anchorFetch) context.Context {
	if s == nil {
		return ctx
	}
	program := filepath.Base(strings.ReplaceAll(request.process, "\\", "/"))
	if len(program) > 128 || strings.ContainsAny(program, "\x00\t\r\n") {
		program = "unknown"
	}
	r := &fetchRequestTrace{s, s.token(request.id), s.trace.key(request.identity), program}
	ctx = context.WithValue(ctx, fetchRequestTraceKey{}, r)
	ctx = client.WithNativeCommandTrace(ctx, r.token, s.trace.commands, &s.trace.dropped)
	r.emit("request_received", "", 0)
	return ctx
}
func (r *fetchRequestTrace) emit(phase, outcome string, elapsed int64) {
	r.session.trace.emit(fetchTraceRecord{Source: "daemon", Phase: phase, Connection: r.session.id, Token: r.token, Root: r.session.root, File: r.file, Program: r.program, ProviderPID: r.session.pid.Load(), ElapsedNS: elapsed, Outcome: outcome})
}
func fetchTraceSpan(ctx context.Context, phase string) func(error) {
	r, _ := ctx.Value(fetchRequestTraceKey{}).(*fetchRequestTrace)
	if r == nil {
		return func(error) {}
	}
	started := time.Now()
	r.emit(phase, "begin", 0)
	return func(err error) {
		outcome := "ok"
		if err != nil {
			outcome = "error"
		}
		if errors.Is(err, context.Canceled) {
			outcome = "canceled"
		}
		if errors.Is(err, context.DeadlineExceeded) {
			outcome = "deadline"
		}
		r.emit(phase, outcome, time.Since(started).Nanoseconds())
	}
}

func (s *anchorFetchSession) native(raw string) {
	if s == nil {
		return
	}
	var n fetchNativeTrace
	if len(raw) > 2048 || json.Unmarshal([]byte(raw), &n) != nil || n.Schema != "filees.cfapi-fetch-native/v1" || n.ID < 0 || n.Offset < 0 || n.Length < 0 || n.ProviderPID != s.pid.Load() {
		s.trace.dropped.Add(1)
		return
	}
	switch n.Phase {
	case "ready", "request", "waiting", "daemon_answer", "transfer_begin", "transfer_end", "fetch_end", "cancel", "capacity_refused", "request_invalid":
	case "tree_begin", "tree_end", "tree_open_begin", "tree_open_end", "tree_guard_begin", "tree_guard_acquired", "tree_inspect_end",
		"tree_disposition_begin", "tree_disposition_end", "tree_close_begin", "tree_close_end", "tree_trace_limit",
		"fetch_guard_wait", "fetch_guard_acquired", "fetch_mutation_refused", "delete_callback_begin", "delete_callback_owned", "delete_callback_forward",
		"delete_execute_begin", "delete_execute_end", "delete_completion":
	default:
		s.trace.dropped.Add(1)
		return
	}
	if n.Operation != "" {
		token, ok := strings.CutPrefix(n.Operation, "state-")
		value, err := strconv.ParseUint(token, 10, 64)
		if !ok || err != nil || value == 0 || strconv.FormatUint(value, 10) != token || len(n.Operation) > 63 {
			s.trace.dropped.Add(1)
			return
		}
	}
	for _, key := range []string{n.FileID, n.RequestKey, n.TransferKey} {
		if len(key) != 16 {
			s.trace.dropped.Add(1)
			return
		}
		if _, err := hex.DecodeString(key); err != nil {
			s.trace.dropped.Add(1)
			return
		}
	}
	if n.Phase == "ready" {
		s.nativeReady.Store(true)
	}
	r := fetchTraceRecord{At: time.UnixMilli(n.AtMS).UTC(), Source: "native", Phase: n.Phase, Connection: s.id, Root: s.root, ProviderPID: n.ProviderPID, Native: &n}
	if n.ID > 0 {
		r.Token = s.token(strconv.Itoa(n.ID))
	} else if n.Operation != "" {
		r.Token = s.token(n.Operation)
	}
	s.trace.emit(r)
}

// Files are exclusive and never overwritten. At most four 2MiB chunks exist;
// exhaustion stops capture explicitly, rather than silently losing its start.
func (c *anchorFetchTrace) run(ctx context.Context) {
	defer close(c.done)
	defer c.stopped.Store(true)
	if err := c.write(ctx); err != nil && c.warn != nil {
		c.warn(err)
	}
}
func (c *anchorFetchTrace) write(ctx context.Context) (result error) {
	if st, err := os.Lstat(c.directory); err == nil && (!st.IsDir() || st.Mode()&os.ModeSymlink != 0) {
		return errors.New("fetch trace directory is not plain")
	}
	if err := privatefile.EnsureDir(c.directory); err != nil {
		return err
	}
	if err := privatefile.Verify(c.directory); err != nil {
		return err
	}
	root, err := os.OpenRoot(c.directory)
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	entries, err := dir.ReadDir(c.fileCount + 1)
	dir.Close()
	if err != nil && err != io.EOF {
		return err
	}
	remaining := c.fileCount - len(entries)
	if remaining <= 0 {
		return errors.New("fetch trace retention full; preserve or remove prior traces explicitly")
	}
	// Shared fixed slots keep the disk bound even if two collectors overlap
	// during shutdown/startup. O_EXCL resolves a race by stopping one capture,
	// never by waiting, overwriting evidence or allocating a fifth filename.
	occupied := make(map[string]bool, len(entries))
	for _, entry := range entries {
		occupied[entry.Name()] = true
	}
	var slots []string
	for index := 0; index < c.fileCount; index++ {
		name := fmt.Sprintf("fetch-%02d.jsonl", index)
		if !occupied[name] {
			slots = append(slots, name)
		}
	}
	var file *os.File
	var buffer *bufio.Writer
	used := 0
	chunk := 0
	defer func() {
		if buffer != nil {
			result = errors.Join(result, buffer.Flush())
		}
		if file != nil {
			result = errors.Join(result, file.Close())
		}
	}()
	writeRaw := func(r fetchTraceRecord) error {
		r.Schema = fetchTraceSchema
		r.Session = c.session
		r.Lost = c.dropped.Load()
		if r.At.IsZero() {
			r.At = time.Now().UTC()
		}
		raw, e := json.Marshal(r)
		if e != nil {
			return e
		}
		n, e := buffer.Write(append(raw, '\n'))
		used += n
		return e
	}
	openChunk := func() error {
		name := slots[chunk]
		var e error
		file, e = root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return e
		}
		if e = privatefile.Harden(filepath.Join(c.directory, name)); e != nil {
			return e
		}
		if e = privatefile.Verify(filepath.Join(c.directory, name)); e != nil {
			return e
		}
		buffer = bufio.NewWriterSize(file, 16<<10)
		used = 0
		chunk++
		return writeRaw(fetchTraceRecord{Source: "capture", Phase: "chunk_begin", Version: version, Outcome: "capture_requires_native_ready_and_no_gaps"})
	}
	if err := openChunk(); err != nil {
		return err
	}
	appendRecord := func(r fetchTraceRecord) error {
		// Every frame is schema-limited; reserve room for a terminal limit marker.
		if used+4096 > c.fileLimit {
			if chunk >= remaining {
				_ = writeRaw(fetchTraceRecord{Source: "capture", Phase: "capture_end", Outcome: "size_limit_incomplete"})
				return io.EOF
			}
			if err := writeRaw(fetchTraceRecord{Source: "capture", Phase: "chunk_end", Outcome: "continued"}); err != nil {
				return err
			}
			if err := buffer.Flush(); err != nil {
				return err
			}
			if err := file.Close(); err != nil {
				return err
			}
			file = nil
			if err := openChunk(); err != nil {
				return err
			}
		}
		return writeRaw(r)
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		var record fetchTraceRecord
		select {
		case record = <-c.events:
		case command := <-c.commands:
			record = fetchTraceRecord{At: command.At, Source: "svn", Phase: command.Phase, Token: command.Token, Command: &command}
		case <-ticker.C:
			if err := buffer.Flush(); err != nil {
				return err
			}
			continue
		case <-ctx.Done():
			c.stopped.Store(true)
			for {
				select {
				case record = <-c.events:
				case command := <-c.commands:
					record = fetchTraceRecord{At: command.At, Source: "svn", Phase: command.Phase, Token: command.Token, Command: &command}
				default:
					return writeRaw(fetchTraceRecord{Source: "capture", Phase: "capture_end", Outcome: "stopped_not_proof_of_completed_requests"})
				}
				if err := appendRecord(record); err != nil {
					return err
				}
			}
		}
		if err := appendRecord(record); err != nil {
			return err
		}
	}
}

func (m *anchorManager) fetchSession(root string, repoIDs ...string) *anchorFetchSession {
	// Optional diagnostic scope only; no effect on admission or provider work.
	if selected := os.Getenv("FILEES_CFAPI_TRACE_REPO"); selected != "" && (len(repoIDs) != 1 || repoIDs[0] != selected) {
		return nil
	}
	return m.fetchDiagnostics.Load().connection(root, repoIDs...)
}
