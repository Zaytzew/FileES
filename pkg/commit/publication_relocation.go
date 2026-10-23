package commit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type relocationIntent struct {
	name  string
	raw   []byte
	value map[string]json.RawMessage
}

// PublicationRelocationProof is read-only. It binds the entire unfinished
// publication and previous-owner evidence, not merely the transaction UUID.
// Only the stopped, verified relocation coordinator may persist this proof
// outside the WC. target is allowed solely for restart after a partial rebind.
func PublicationRelocationProof(root, source, target, repoID, url string) (string, error) {
	_, proof, err := publicationRelocationState(root, source, target, repoID, url)
	return proof, err
}

func relocationRead(root, rel string, limit int64) ([]byte, error) {
	p := filepath.Join(root, filepath.FromSlash(rel))
	for parent := filepath.Dir(p); ; parent = filepath.Dir(parent) {
		st, err := os.Lstat(parent)
		if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("publication relocation metadata parent is not plain")
		}
		if parent == root {
			break
		}
		if parent == filepath.Dir(parent) {
			return nil, errors.New("metadata escaped relocation root")
		}
	}
	st, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > limit {
		return nil, errors.New("invalid publication relocation metadata")
	}
	return os.ReadFile(p)
}

func publicationRelocationState(root, source, target, repoID, url string) ([]relocationIntent, string, error) {
	if !filepath.IsAbs(root) || !filepath.IsAbs(source) || !filepath.IsAbs(target) || root != filepath.Clean(root) || source != filepath.Clean(source) || target != filepath.Clean(target) || source == target || (root != source && root != target) {
		return nil, "", errors.New("invalid publication relocation roots")
	}
	if HasPendingLocalTransaction(root) {
		return nil, "", errors.New("receipted local mutation prevents publication relocation")
	}
	service := &Service{RepoURL: url, repoID: repoID}
	var files []relocationIntent
	ids := map[string]bool{}
	proofParts := map[string]json.RawMessage{}
	for _, name := range []string{"transaction.json", "previous-transaction.json"} {
		raw, err := relocationRead(root, ".filees/commit_cache/"+name, 64<<20)
		if err != nil {
			return nil, "", err
		}
		if raw == nil {
			if name == "transaction.json" {
				return nil, "", errors.New("missing unfinished publication")
			}
			continue
		}
		var value map[string]json.RawMessage
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, "", err
		}
		var wc string
		if err := json.Unmarshal(value["wc"], &wc); err != nil || (wc != source && wc != target) || (root == source && wc != source) {
			return nil, "", errors.New("publication belongs to another working copy")
		}
		in, err := service.readIntentFile(wc, filepath.Join(root, ".filees", "commit_cache", name))
		if err != nil || in == nil {
			return nil, "", fmt.Errorf("invalid relocation publication: %v", err)
		}
		if in.RepoID != repoID || in.RepoURL != url {
			return nil, "", errors.New("publication repository differs")
		}
		if name == "transaction.json" && in.Phase == "done" {
			return nil, "", errors.New("publication no longer requires relocation")
		}
		ids[in.ID] = true
		files = append(files, relocationIntent{name, raw, value})
		// Normalize only the path: preserve and bind unknown JSON members too.
		copyValue := make(map[string]json.RawMessage, len(value))
		for k, v := range value {
			copyValue[k] = v
		}
		copyValue["wc"], _ = json.Marshal(source)
		canonical, err := json.Marshal(copyValue)
		if err != nil {
			return nil, "", err
		}
		proofParts[name] = canonical
	}
	writer, err := relocationRead(root, ".svn/filees-native-writer-v1", 512)
	if err != nil {
		return nil, "", err
	}
	if len(writer) != 0 {
		text := string(writer)
		if !strings.HasPrefix(text, "filees.native-writer/v1\n") || !strings.HasSuffix(text, "\n") || !ids[strings.TrimSuffix(strings.TrimPrefix(text, "filees.native-writer/v1\n"), "\n")] {
			return nil, "", errors.New("unproven native publication owner")
		}
	}
	proofParts["native_writer"], _ = json.Marshal(writer)
	canonical, err := json.Marshal(proofParts)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(canonical)
	return files, hex.EncodeToString(sum[:]), nil
}

// RebindRelocatedPublication runs only AFTER durable activation of a verified
// target and BEFORE any runtime writer starts. It does not release the native
// owner, retire an attempt, alter the queue, or infer any remote outcome.
// A write-ahead archive and normalized proof make every file boundary resumable.
func RebindRelocatedPublication(source, target, repoID, url, expected string) error {
	return rebindRelocatedPublication(source, target, repoID, url, expected, nil)
}

func rebindRelocatedPublication(source, target, repoID, url, expected string, checkpoint func(string) error) error {
	if len(expected) != 64 {
		return errors.New("missing private relocation proof")
	}
	files, proof, err := publicationRelocationState(target, source, target, repoID, url)
	if err != nil {
		return err
	}
	if proof != expected {
		return errors.New("publication changed after relocation snapshot")
	}
	for _, file := range files {
		var wc string
		_ = json.Unmarshal(file.value["wc"], &wc)
		archive := "relocated-" + expected + "-" + file.name
		prior, err := relocationRead(target, ".filees/commit_cache/"+archive, 64<<20)
		if err != nil {
			return err
		}
		if prior == nil {
			if wc != source {
				return errors.New("rebound publication lacks original archive")
			}
			if err := atomicWriteStringInExistingDir(filepath.Join(target, ".filees", "commit_cache", archive), string(file.raw)); err != nil {
				return err
			}
			if checkpoint != nil {
				if err := checkpoint("archive:" + file.name); err != nil {
					return err
				}
			}
		} else {
			var original map[string]json.RawMessage
			if err := json.Unmarshal(prior, &original); err != nil {
				return err
			}
			var originalWC string
			_ = json.Unmarshal(original["wc"], &originalWC)
			if originalWC != source {
				return errors.New("relocation archive source differs")
			}
			original["wc"], _ = json.Marshal(target)
			want, _ := json.Marshal(original)
			current := make(map[string]json.RawMessage, len(file.value))
			for k, v := range file.value {
				current[k] = v
			}
			current["wc"], _ = json.Marshal(target)
			got, _ := json.Marshal(current)
			if string(want) != string(got) {
				return errors.New("relocation archive differs from publication")
			}
		}
		if wc == target {
			continue
		}
		file.value["wc"], _ = json.Marshal(target)
		if err := atomicWriteJSONSliceInExistingDir(filepath.Join(target, ".filees", "commit_cache", file.name), file.value); err != nil {
			return err
		}
		if checkpoint != nil {
			if err := checkpoint("rebound:" + file.name); err != nil {
				return err
			}
		}
	}
	return nil
}
