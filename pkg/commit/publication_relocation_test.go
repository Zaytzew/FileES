package commit

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func publicationRelocationFixture(t *testing.T) (string, string, string, string) {
	t.Helper()
	base := t.TempDir()
	source, target := filepath.Join(base, "source"), filepath.Join(base, "target")
	for _, dir := range []string{filepath.Join(source, ".svn"), filepath.Join(source, ".filees", "commit_cache")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"transaction.json", "previous-transaction.json"} {
		id, phase := "6d618af0-b0f3-4818-9286-beb2077afaf4", "attempting"
		if name != "transaction.json" {
			id, phase = "724a3c67-63de-41d7-8ec6-d225c3234622", "done"
		}
		raw, _ := json.Marshal(map[string]any{"schema": transactionSchema, "id": id, "repo_id": "repo", "repo_url": "svn+ssh://host/repo", "wc": source, "phase": phase, "first_revision": 513, "revision": 0, "paths": []string{"draft.txt"}, "future_member": map[string]any{"preserve": "unchanged"}})
		if err := os.WriteFile(filepath.Join(source, ".filees", "commit_cache", name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writer := "filees.native-writer/v1\n6d618af0-b0f3-4818-9286-beb2077afaf4\n"
	if err := os.WriteFile(filepath.Join(source, ".svn", "filees-native-writer-v1"), []byte(writer), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, ".filees", "commit_cache", "cache.json"), []byte("all pending entries"), 0600); err != nil {
		t.Fatal(err)
	}
	proof, err := PublicationRelocationProof(source, source, target, "repo", "svn+ssh://host/repo")
	if err != nil {
		t.Fatal(err)
	}
	return source, target, proof, writer
}

func TestPublicationRelocationRebindPreservesHoldQueueAndOwner(t *testing.T) {
	source, target, proof, writer := publicationRelocationFixture(t)
	original, _ := os.ReadFile(transactionPath(source))
	if err := os.Rename(source, target); err != nil {
		t.Fatal(err)
	}
	service := &Service{RepoURL: "svn+ssh://host/repo", repoID: "repo"}
	if _, err := service.readIntent(target); err == nil {
		t.Fatal("old binding was silently accepted")
	}
	for range 2 {
		if err := RebindRelocatedPublication(source, target, "repo", service.RepoURL, proof); err != nil {
			t.Fatal(err)
		}
	}
	in, err := service.readIntent(target)
	if err != nil || in.WC != target || in.Phase != "attempting" || in.FirstRevision != 513 || in.ID != "6d618af0-b0f3-4818-9286-beb2077afaf4" || !HasUnresolvedCommit(target) {
		t.Fatal(in, err)
	}
	archive, err := os.ReadFile(filepath.Join(target, ".filees", "commit_cache", "relocated-"+proof+"-transaction.json"))
	if err != nil || !bytes.Equal(archive, original) {
		t.Fatal("original receipt lost", err)
	}
	raw, _ := os.ReadFile(transactionPath(target))
	var value map[string]json.RawMessage
	_ = json.Unmarshal(raw, &value)
	var extra map[string]string
	_ = json.Unmarshal(value["future_member"], &extra)
	if extra["preserve"] != "unchanged" {
		t.Fatal("unknown member lost", string(value["future_member"]))
	}
	raw, _ = os.ReadFile(filepath.Join(target, ".filees", "commit_cache", "cache.json"))
	if string(raw) != "all pending entries" {
		t.Fatal("queue changed")
	}
	raw, _ = os.ReadFile(filepath.Join(target, ".svn", "filees-native-writer-v1"))
	if string(raw) != writer {
		t.Fatal("owner released")
	}
}

func TestPublicationRelocationResumesEveryRebindBoundary(t *testing.T) {
	for _, stop := range []string{"archive:transaction.json", "rebound:transaction.json", "archive:previous-transaction.json", "rebound:previous-transaction.json"} {
		t.Run(stop, func(t *testing.T) {
			source, target, proof, _ := publicationRelocationFixture(t)
			if err := os.Rename(source, target); err != nil {
				t.Fatal(err)
			}
			err := rebindRelocatedPublication(source, target, "repo", "svn+ssh://host/repo", proof, func(point string) error {
				if point == stop {
					return errors.New("power interruption")
				}
				return nil
			})
			if err == nil {
				t.Fatal("checkpoint not reached")
			}
			if err := RebindRelocatedPublication(source, target, "repo", "svn+ssh://host/repo", proof); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPublicationRelocationRefusalsDoNotMutate(t *testing.T) {
	for _, variant := range []string{"proof", "repo", "source", "owner", "receipt", "changed", "corrupt", "archive", "missing-archive"} {
		t.Run(variant, func(t *testing.T) {
			source, target, proof, _ := publicationRelocationFixture(t)
			if err := os.Rename(source, target); err != nil {
				t.Fatal(err)
			}
			repo := "repo"
			switch variant {
			case "proof":
				proof = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			case "repo":
				repo = "other"
			case "source":
				source += "-other"
			case "owner":
				_ = os.WriteFile(filepath.Join(target, ".svn", "filees-native-writer-v1"), []byte("filees.native-writer/v1\nforeign\n"), 0600)
			case "receipt":
				_ = os.MkdirAll(filepath.Join(target, ".filees", "state"), 0700)
				_ = os.WriteFile(filepath.Join(target, ".filees", "state", RemoteTreePendingName), []byte("pending"), 0600)
			case "changed", "missing-archive":
				raw, _ := os.ReadFile(transactionPath(target))
				var v map[string]any
				_ = json.Unmarshal(raw, &v)
				if variant == "changed" {
					v["first_revision"] = 514
				} else {
					v["wc"] = target
				}
				raw, _ = json.Marshal(v)
				_ = os.WriteFile(transactionPath(target), raw, 0600)
			case "corrupt":
				_ = os.WriteFile(transactionPath(target), []byte("broken"), 0600)
			case "archive":
				_ = os.WriteFile(filepath.Join(target, ".filees", "commit_cache", "relocated-"+proof+"-transaction.json"), []byte(`{"wc":"foreign"}`), 0600)
			}
			before, _ := os.ReadFile(transactionPath(target))
			if err := RebindRelocatedPublication(source, target, repo, "svn+ssh://host/repo", proof); err == nil {
				t.Fatal("unsafe rebind accepted")
			}
			after, _ := os.ReadFile(transactionPath(target))
			if !bytes.Equal(before, after) {
				t.Fatal("refusal changed intent")
			}
		})
	}
}
