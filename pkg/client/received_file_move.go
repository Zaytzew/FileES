package client

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// CompleteRootHistory reads (base, head] with repository-relative paths.
// A gap, unreadable revision or subtree URL cannot establish path continuity.
func (c *execClient) CompleteRootHistory(ctx context.Context, root string, base, head int64) ([]HistoryCommit, error) {
	server, err := c.nativeTargetInfo(ctx, root)
	if err != nil {
		return nil, err
	}
	if server.URL != root || server.ReposRootURL != root || server.Revision < head {
		return nil, errors.New("repository root or revision differs")
	}
	return c.completeHistory(ctx, root, base, head)
}

func (c *execClient) completeHistory(ctx context.Context, root string, base, head int64) ([]HistoryCommit, error) {
	span := head - base
	if base < 1 || span <= 0 || span > 4096 {
		return nil, errors.New("revision range outside verifiable history")
	}
	rows, err := c.HistoryLog(ctx, root, head, base+1, int(span))
	if err != nil {
		return nil, err
	}
	if int64(len(rows)) != span {
		return nil, errors.New("incomplete repository history")
	}
	for i, row := range rows {
		if row.Revision != head-int64(i) || len(row.Changes) == 0 {
			return nil, errors.New("missing changed paths in repository history")
		}
	}
	return rows, nil
}

func receivedFileDestination(rows []HistoryCommit, source string) (string, int64) {
	var dest string
	var moved int64
	// Oldest first, so a later replacement of either endpoint invalidates proof.
	for i := len(rows) - 1; i >= 0; i-- {
		row := rows[i]
		var copyTo string
		var deleted bool
		for _, ch := range row.Changes {
			p := strings.ToLower(ch.Path)
			if p == "" || strings.HasPrefix(strings.ToLower(source), p+"/") {
				return "", 0
			}
			if strings.EqualFold(ch.Path, source) {
				if ch.Path != source || ch.Action != "D" || ch.Kind != "file" || dest != "" || deleted {
					return "", 0
				}
				deleted = true
			}
			if strings.EqualFold(ch.CopyFromPath, source) {
				if ch.CopyFromPath != source || ch.CopyFromRevision != row.Revision-1 || ch.Kind != "file" || ch.Action != "A" || copyTo != "" || !remoteTreePath(ch.Path) {
					return "", 0
				}
				copyTo = ch.Path
			}
			if dest != "" && (strings.HasPrefix(strings.ToLower(dest), p+"/") || strings.EqualFold(ch.Path, dest) && (ch.Path != dest || ch.Action != "M" || ch.Kind != "file")) {
				return "", 0
			}
		}
		if deleted || copyTo != "" {
			if !deleted || copyTo == "" || strings.EqualFold(copyTo, source) {
				return "", 0
			}
			dest, moved = copyTo, row.Revision
		}
	}
	return dest, moved
}

// ReceivedMissingFileRevision proves an incoming file move using the missing
// node’s own BASE, even when the sparse root is at another revision.
func (c *execClient) ReceivedMissingFileRevision(ctx context.Context, wc, root, source string) (int64, error) {
	if !nativeWCOps(c) || !remoteTreePath(source) {
		return 0, nil
	}
	u, err := url.Parse(root)
	if err != nil {
		return 0, err
	}
	nodeURL := func(rel string) string {
		node := *u
		node.Path, node.RawPath = strings.TrimSuffix(node.Path, "/")+"/"+rel, ""
		return node.String()
	}
	victim, err := c.nativeInfo(ctx, wc, source)
	if err != nil {
		return 0, err
	}
	if victim.URL != nodeURL(source) || victim.ReposRootURL != root || victim.Kind != "file" || victim.Revision < 1 {
		return 0, nil
	}
	server, err := c.nativeTargetInfo(ctx, root)
	if err != nil {
		return 0, err
	}
	if server.URL != root || server.ReposRootURL != root || server.ReposUUID != victim.ReposUUID || server.Revision <= victim.Revision {
		return 0, nil
	}
	// A file still visible at its old name is an ordinary local removal.
	dirURL := root
	if dir := path.Dir(source); dir != "." {
		dirURL = nodeURL(dir)
	}
	entries, err := c.HistoryList(ctx, dirURL, server.Revision)
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		if strings.EqualFold(entry.Name, path.Base(source)) {
			return 0, nil
		}
	}
	rows, err := c.completeHistory(ctx, root, victim.Revision, server.Revision)
	if err != nil {
		return 0, err
	}
	dest, moved := receivedFileDestination(rows, source)
	if dest == "" {
		return 0, nil
	}
	local, err := c.nativeInfo(ctx, wc, dest)
	if err != nil {
		return 0, err
	}
	if local.Kind != "file" || local.URL != nodeURL(dest) || local.ReposUUID != victim.ReposUUID || local.Revision < moved || local.Revision > server.Revision {
		return 0, nil
	}
	return server.Revision, nil
}

// UpdateReceivedMissingFile runs under the service writer and its durable
// recovery fence. Never update a source that appeared again during proof.
func (c *execClient) UpdateReceivedMissingFile(ctx context.Context, wc, source string, revision int64) error {
	if !nativeWCOps(c) || !remoteTreePath(source) || revision < 1 {
		return errors.New("invalid received file update")
	}
	if _, err := os.Lstat(filepath.Join(wc, filepath.FromSlash(source))); !os.IsNotExist(err) {
		return errors.Join(err, errors.New("previously missing file is no longer absent"))
	}
	status, err := c.Status(ctx, wc, []string{source})
	if err != nil {
		return err
	}
	if len(status) != 1 || filepath.ToSlash(status[0].Path) != source || status[0].Item != "missing" || status[0].Conflicted || (status[0].Props != "none" && status[0].Props != "normal") {
		return errors.New("previously missing file status changed")
	}
	if err := c.nativeRequireUpdateChanges(ctx); err != nil {
		return err
	}
	result, err := c.nativeRemote(ctx, wc, "update", "--wc", wc, "--depth", "empty", "--revision", strconv.FormatInt(revision, 10), "--", source)
	if err != nil {
		return err
	}
	out, err := nativeUpdateReceipt(result)
	if err != nil {
		return err
	}
	conflicts, valid := UpdateConflicts(out)
	if !valid || len(conflicts) != 0 || result["revision"] != float64(revision) {
		return fmt.Errorf("incomplete update of previously moved file %q", source)
	}
	return nil
}
