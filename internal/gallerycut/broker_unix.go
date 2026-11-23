//go:build linux || openbsd

// Package gallerycut serves a private Gallery reader control descriptor.
// It does not authenticate sessions or expose a listener.
package gallerycut

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"filees/internal/fsdurable"
	"filees/internal/storagewatch"
	"filees/pkg/repoworker"
	"filees/public-shares/storage"
	"github.com/google/uuid"
)

// Paths come exclusively from the supervisor. CacheDir must already exist.
// Settle, if supplied, must confirm both child exit and cleanup after a lost
// release. It must bound its own wait; absence of proof leaves a durable hold.
type Broker struct {
	Gate     storagewatch.Gate
	RealmID  string // bound by the authenticated supervisor, never from the wire
	CacheDir string
	MaxCut   time.Duration
	Settle   func(id string) error
}

var noSpace = errors.New("insufficient playback volume space")

type request struct {
	op, id, lease              string
	size                       int64
	published, leftover, files *int64
	names                      []string
}
type reply struct {
	OK     bool   `json:"ok"`
	Lease  string `json:"lease,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// read consumes exactly one bounded newline-terminated frame. Reject duplicate
// and unknown fields rather than interpreting two different requests as one.
func read(r *bufio.Reader) (request, error) {
	var q request
	line, err := r.ReadSlice('\n')
	if err != nil {
		if len(line) > 0 && errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return q, err
	}
	d := json.NewDecoder(bytes.NewReader(line))
	tok, err := d.Token()
	bad := errors.New("invalid cut frame")
	if err != nil || tok != json.Delim('{') {
		return q, bad
	}
	seen := map[string]bool{}
	for d.More() {
		k, e := d.Token()
		key, ok := k.(string)
		if e != nil || !ok || seen[key] {
			return q, bad
		}
		seen[key] = true
		switch key {
		case "op":
			err = d.Decode(&q.op)
		case "id":
			err = d.Decode(&q.id)
		case "lease":
			err = d.Decode(&q.lease)
		case "bytes":
			err = d.Decode(&q.size)
		case "published":
			err = d.Decode(&q.published)
		case "leftover":
			err = d.Decode(&q.leftover)
		case "leftover_files":
			err = d.Decode(&q.files)
		case "leftover_names":
			err = d.Decode(&q.names)
		default:
			return q, bad
		}
		if err != nil {
			return q, bad
		}
	}
	if _, err = d.Token(); err != nil {
		return q, bad
	}
	if _, err = d.Token(); err != io.EOF {
		return q, bad
	}
	switch q.op {
	case "cut_acquire":
		if len(seen) != 3 || !seen["bytes"] || q.size <= 0 || len(q.id) != 64 {
			return q, bad
		}
		if !lowerHex(q.id, 64) {
			return q, bad
		}
	case "cut_release":
		if len(seen) != 6 || q.lease == "" || q.names == nil || q.published == nil || q.leftover == nil || q.files == nil || *q.published < 0 || *q.leftover < 0 || *q.files != int64(len(q.names)) || len(q.names) > 2 || (len(q.names) == 0 && *q.leftover != 0) {
			return q, bad
		}
	default:
		return q, bad
	}
	return q, nil
}

// Serve owns the already authenticated, private descriptor. Idle sessions do
// not hold a writer. The absolute cut deadline is never extended by traffic.
func (b Broker) Serve(ctx context.Context, c net.Conn) error {
	defer c.Close()
	if !b.validBinding() || b.MaxCut <= 0 {
		return errors.New("incomplete gallery cut supervisor")
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	if err := b.Reconcile(ctx); err != nil && !errors.Is(err, storagewatch.ErrInstallationStopped) && !errors.Is(err, storagewatch.ErrWriteHeld) && !errors.Is(err, repoworker.ErrFileLockBusy) {
		return err
	}
	r := bufio.NewReaderSize(c, 1024)
	send := json.NewEncoder(c).Encode
	for {
		q, e := read(r)
		if e == io.EOF {
			return nil
		}
		if e != nil {
			return e
		}
		if q.op != "cut_acquire" {
			// A well-formed release on an idle channel owns no lease.
			if err := c.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
				return err
			}
			return errors.Join(errors.New("unexpected cut release"), send(reply{Reason: "unavailable"}))
		}
		if e = c.SetDeadline(time.Now().Add(b.MaxCut)); e != nil {
			return e
		}
		offered := false
		releaseReceived := false
		cutCtx, cancel := context.WithTimeout(ctx, b.MaxCut)
		e = b.Gate.WithSupervisedWriter(cutCtx, func() (bool, error) {
			finished := true
			// At most one admitted Gallery fill across sessions sharing this
			// activation root. Never queue a reader while it owns an entry lock.
			err := repoworker.TryWithFileLock(filepath.Join(b.Gate.Root, ".gallery-cut.lock"), func() error {
				dir, identity, err := openPlayback(b.CacheDir)
				if err != nil {
					return err
				}
				defer dir.Close()
				free, err := storage.Available(b.CacheDir)
				if err != nil {
					return err
				}
				if storage.CheckSpace(free, q.size) != nil {
					return noSpace
				}
				token, err := uuid.NewRandom()
				if err != nil {
					return err
				}
				// The flock vanishes on supervisor death. This second, durable
				// interlock prevents a new reader racing an unaccounted child.
				marker := filepath.Join(b.Gate.Root, ".gallery-cut.pending")
				m, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				if err != nil {
					return err
				}
				_, we := io.WriteString(m, q.id+"\n")
				if err = errors.Join(we, m.Sync(), m.Close()); err != nil {
					return err
				}
				if err = fsdurable.SyncDir(b.Gate.Root); err != nil {
					return err
				}
				clear := func() error {
					if err := os.Remove(marker); err != nil {
						return err
					}
					return fsdurable.SyncDir(b.Gate.Root)
				}
				offered = true
				err = send(reply{OK: true, Lease: token.String()})
				for err == nil {
					var end request
					end, err = read(r)
					if err != nil {
						break
					}
					releaseReceived = end.op == "cut_release"
					if releaseReceived && end.lease == token.String() {
						if !validNames(q.id, end.names) {
							err = errors.New("invalid cut leftover names")
							break
						}
						if len(end.names) > 0 {
							err = b.record(token.String(), cutDebt{Realm: b.RealmID, ID: q.id, Directory: identity, Published: *end.published, Bytes: *end.leftover, Names: end.names})
							if err != nil {
								finished = false
								return err
							}
						}
						err = clear()
						finished = err == nil
						return err
					}
					if end.op == "cut_acquire" {
						err = send(reply{Reason: "unavailable"})
						continue
					}
					err = errors.New("unexpected cut lease")
				}
				finished = false
				if b.Settle != nil {
					cleanup := b.Settle(q.id)
					if cleanup == nil {
						cleanup = clear()
					}
					finished = cleanup == nil
					err = errors.Join(err, cleanup)
				}
				return err
			})
			return finished, err
		})
		cancel()
		if releaseReceived {
			// Both durable result and writer completion precede the wire ACK.
			// Losing this reply must not reopen or re-run the completed cut.
			if err := c.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
				return errors.Join(e, err)
			}
			response := reply{OK: e == nil}
			if e != nil {
				response.Reason = "unavailable"
			}
			if err := send(response); err != nil || e != nil {
				return errors.Join(e, err)
			}
		}
		if e != nil {
			if offered {
				return e
			}
			reason := "unavailable"
			if errors.Is(e, storagewatch.ErrInstallationStopped) {
				reason = "installation_stopped"
			} else if errors.Is(e, noSpace) {
				reason = "capacity"
			}
			if err := send(reply{Reason: reason}); err != nil {
				return err
			}
		}
		if err := c.SetDeadline(time.Time{}); err != nil {
			// A peer can close immediately after its final complete release.
			// At this point no write is outstanding.
			if errors.Is(err, io.ErrClosedPipe) {
				return nil
			}
			return err
		}
	}
}
