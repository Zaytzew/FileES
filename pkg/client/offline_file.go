package client

import (
	"context"
	"errors"
	"net/url"
	"strings"
)

// OfflineFileBase binds the ordinary WC file to the current server node before
// comparing the local and repository bytes. Raw downloads are not working representations
// for files with keyword, symlink or newline translation.
func (c *execClient) OfflineFileBase(ctx context.Context, wc, root, rel string) (fileURL string, changed int64, err error) {
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	target := strings.TrimSuffix(root, "/") + "/" + strings.Join(parts, "/")
	local, err := c.nativeInfo(ctx, wc, rel)
	if err != nil {
		return "", 0, err
	}
	if local.Kind != "file" || local.URL != target || local.ReposRootURL != root {
		return "", 0, errors.New("unbound working file")
	}
	remote, err := c.nativeTargetInfo(ctx, target)
	if err != nil {
		return "", 0, err
	}
	if remote.Kind != "file" || remote.URL != target || remote.ReposUUID != local.ReposUUID || remote.ReposRootURL != root || remote.LastChangedRev != local.LastChangedRev || remote.LastChangedRev < 1 {
		return "", 0, errors.New("working file is not at the current server version")
	}
	for _, prop := range []string{"svn:special", "svn:keywords", "svn:eol-style"} {
		value, err := c.nativePropget(ctx, wc, prop, []string{rel})
		if err != nil {
			return "", 0, err
		}
		if value != "" {
			return "", 0, errors.New("file requires SVN content translation")
		}
	}
	return target, remote.LastChangedRev, nil
}
