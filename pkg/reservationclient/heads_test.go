package reservationclient

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	v1 "filees/pkg/reservation/v1"
)

func TestHeadBatchPinnedExchange(t *testing.T) {
	req := v1.HeadRequest{Schema: v1.HeadSchema, Scope: strings.Repeat("a", 64), IDs: []string{testRepoID}}
	for _, tc := range []struct {
		name, msg  string
		exit       uint32
		ok, legacy bool
	}{
		{"r0", "", 0, true, false}, {"missing row", "", 0, false, false}, {"wrong activation", "", 0, false, false},
		{"old server", `serving-state request parse: json: unknown field "scope"`, 65, false, true},
		{"old forced entry", "serving-state request parse: json: unknown field \"scope\"\nfilees-client-entry reservation: exit status 65", 70, false, true},
		{"wrong inner status", "serving-state request parse: reservation request schema mismatch\nfilees-client-entry reservation: exit status 75", 70, false, false},
		{"extra diagnostic", "denied\nserving-state request parse: reservation request schema mismatch\nfilees-client-entry reservation: exit status 65", 70, false, false},
		{"wrapped authorization", "access refused\nfilees-client-entry reservation: exit status 65", 70, false, false},
		{"authorization", "access refused", 65, false, false}, {"wrong exit", `serving-state request parse: json: unknown field "scope"`, 70, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host, _ := generateKey(t)
			signer, key := generateKey(t)
			addr := startReservationSSHResponse(t, host, signer.PublicKey(), func(in *bufio.Reader, out, diagnostic *bytes.Buffer) uint32 {
				line, _ := in.ReadBytes('\n')
				parsed, err := v1.ParseHeadRequest(line)
				if err != nil || parsed.Scope != req.Scope {
					return 70
				}
				if tc.exit != 0 {
					diagnostic.WriteString(tc.msg + "\n")
					return tc.exit
				}
				zero := int64(0)
				r := v1.HeadResponse{Schema: req.Schema, Scope: req.Scope, Server: "lab", Client: testRepoID, Realm: testRepoID, Entries: []v1.HeadEntry{{ID: testRepoID, UUID: testRepoID, Revision: &zero}}}
				if tc.name == "missing row" {
					r.Entries = nil
				}
				if tc.name == "wrong activation" {
					r.Client = "wrong"
				}
				json.NewEncoder(out).Encode(r)
				return 0
			})
			c := configuredClient(t, addr, host.PublicKey(), key)
			r, err := c.FetchHeads(t.Context(), req, "lab", testRepoID, testRepoID)
			if (err == nil) != tc.ok || errors.Is(err, ErrBatchUnsupported) != tc.legacy {
				t.Fatal(r, err)
			}
		})
	}
}

func TestHeadBatch55OverOneSSHSession(t *testing.T) {
	host, _ := generateKey(t)
	signer, key := generateKey(t)
	var calls atomic.Int32
	addr := startReservationSSHResponse(t, host, signer.PublicKey(), func(in *bufio.Reader, out, _ *bytes.Buffer) uint32 {
		calls.Add(1)
		raw, _ := in.ReadBytes('\n')
		req, err := v1.ParseHeadRequest(raw)
		if err != nil || len(req.IDs) != 55 {
			return 65
		}
		r := v1.HeadResponse{Schema: req.Schema, Scope: req.Scope, Server: "lab", Client: testRepoID, Realm: testRepoID}
		rev := int64(7)
		for _, id := range req.IDs {
			r.Entries = append(r.Entries, v1.HeadEntry{ID: id, UUID: id, Revision: &rev})
		}
		json.NewEncoder(out).Encode(r)
		return 0
	})
	req := v1.HeadRequest{Schema: v1.HeadSchema, Scope: strings.Repeat("b", 64)}
	for i := 0; i < 55; i++ {
		req.IDs = append(req.IDs, fmt.Sprintf("00000000-0000-4000-8000-%012d", i))
	}
	c := configuredClient(t, addr, host.PublicKey(), key)
	r, err := c.FetchHeads(t.Context(), req, "lab", testRepoID, testRepoID)
	if err != nil || len(r.Entries) != 55 || calls.Load() != 1 {
		t.Fatal(err, len(r.Entries), calls.Load())
	}
}
