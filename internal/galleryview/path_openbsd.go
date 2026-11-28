package galleryview

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// EvalSymlinks stats each ancestor. Under unveil the leaf can be visible
// while its parent is intentionally hidden. OpenBSD realpath(1) asks the
// kernel for the complete canonical path without unveiling those parents.
const CanonicalPathTool = "/usr/bin/realpath"

func init() {
	canonicalDirectory = func(path string) (string, error) {
		name, e := filepath.EvalSymlinks(path)
		if !errors.Is(e, os.ErrNotExist) {
			return name, e
		}
		if _, e = os.Lstat(path); e != nil {
			return "", e
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, CanonicalPathTool, path)
		cmd.Env = []string{"LC_CTYPE=C.UTF-8"}
		raw, e := cmd.Output()
		if e != nil {
			return "", e
		}
		name, ok := strings.CutSuffix(string(raw), "\n")
		if !ok || name != path {
			return "", errors.New("cannot confirm canonical Gallery directory")
		}
		return name, nil
	}
}
