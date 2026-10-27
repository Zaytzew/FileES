package reservationclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	reservationv1 "filees/pkg/reservation/v1"
)

func TestBatchPinnedSSHNegotiation(t *testing.T) {
	for _, mode := range []string{"ok", "old-schema", "old-field", "denied", "broken", "trailing", "oversize", "item-too-large", "item-error-wrong-exit"} {
		t.Run(mode, func(t *testing.T) {
			host, _ := generateKey(t)
			identity, private := generateKey(t)
			address := startReservationSSHResponse(t, host, identity.PublicKey(), func(in *bufio.Reader, out, stderr *bytes.Buffer) uint32 {
				line, _ := in.ReadString('\n')
				req, err := reservationv1.ParseBatchRequest([]byte(line))
				if err != nil {
					t.Error(err)
					return 1
				}
				switch mode {
				case "item-too-large", "item-error-wrong-exit":
					stderr.WriteString("reservation batch: reservation batch item exceeds limit\n")
					if mode == "item-too-large" {
						return 70
					}
					return 1
				case "old-schema":
					stderr.WriteString("reservation request schema mismatch")
					return 1
				case "old-field":
					stderr.WriteString(`json: unknown field "scope"`)
					return 1
				case "denied":
					stderr.WriteString("access denied")
					return 1
				case "broken":
					out.WriteString(`{"schema":"broken"}`)
					return 0
				case "oversize":
					out.Write(bytes.Repeat([]byte("x"), reservationv1.BatchMaxResponseBytes+1))
					return 0
				}
				json.NewEncoder(out).Encode(reservationv1.BatchResponse{Schema: reservationv1.BatchSchema, Scope: req.Scope, ServerID: "lab", ClientID: testRepoID, RealmID: testRepoID, Repositories: []string{}, Entries: []reservationv1.BatchEntry{}})
				if mode == "trailing" {
					out.WriteString("{}")
				}
				return 0
			})
			c := configuredClient(t, address, host.PublicKey(), private)
			_, err := c.FetchBatch(t.Context(), reservationv1.BatchRequest{Schema: reservationv1.BatchSchema, Scope: strings.Repeat("a", 64)})
			if (err == nil) != (mode == "ok") || errors.Is(err, ErrBatchUnsupported) != (strings.HasPrefix(mode, "old-")) {
				t.Fatalf("%s: %v", mode, err)
			}
			if errors.Is(err, ErrBatchItemTooLarge) != (mode == "item-too-large") {
				t.Fatalf("capacity classification: %s: %v", mode, err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err = c.FetchBatch(ctx, reservationv1.BatchRequest{Schema: reservationv1.BatchSchema, Scope: strings.Repeat("a", 64)}); err == nil || errors.Is(err, ErrBatchUnsupported) || errors.Is(err, ErrBatchItemTooLarge) {
				t.Fatal("cancel negotiated legacy")
			}
		})
	}
}

func TestPagedBatchPinnedSSHAndExplicitNegotiation(t *testing.T) {
	for _, mode := range []string{"ok", "old", "denied", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			host, _ := generateKey(t)
			identity, private := generateKey(t)
			address := startReservationSSHResponse(t, host, identity.PublicKey(), func(in *bufio.Reader, out, stderr *bytes.Buffer) uint32 {
				line, _ := in.ReadString('\n')
				req, err := reservationv1.ParseBatchRequest([]byte(line))
				if err != nil || req.Schema != reservationv1.BatchPagedSchema {
					t.Error("wrong request", err)
					return 1
				}
				if mode == "old" {
					stderr.WriteString("reservation request schema mismatch")
					return 1
				}
				if mode == "denied" {
					stderr.WriteString("access denied")
					return 1
				}
				chunk := &reservationv1.BatchChunk{Total: 9 << 20, Data: bytes.Repeat([]byte("x"), reservationv1.BatchChunkBytes)}
				if mode == "malformed" {
					chunk.Total = reservationv1.BatchMaxItemBytes + 1
				}
				r := reservationv1.BatchResponse{Schema: reservationv1.BatchPagedSchema, Scope: req.Scope, ServerID: "lab", ClientID: testRepoID, RealmID: testRepoID, Repositories: []string{testRepoID}, Entries: []reservationv1.BatchEntry{{RepoID: testRepoID, Version: strings.Repeat("a", 64), AsOf: time.Now(), Generation: "1", Chunk: chunk}}}
				json.NewEncoder(out).Encode(r)
				return 0
			})
			c := configuredClient(t, address, host.PublicKey(), private)
			r, err := c.FetchPagedBatch(t.Context(), reservationv1.BatchRequest{Schema: reservationv1.BatchPagedSchema, Scope: strings.Repeat("b", 64)})
			if (err == nil) != (mode == "ok") || errors.Is(err, ErrBatchUnsupported) != (mode == "old") {
				t.Fatal(mode, err)
			}
			if mode == "ok" && len(r.Entries[0].Chunk.Data) != reservationv1.BatchChunkBytes {
				t.Fatal("chunk changed on wire")
			}
		})
	}
}
