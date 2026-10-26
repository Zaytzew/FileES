// Package snapshotfile coordinates short metadata reads with atomic file
// replacement inside one process. It is not a working-copy or process lease.
package snapshotfile

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

type pathGate struct {
	mu   sync.RWMutex
	refs int
}

var gates = struct {
	sync.Mutex
	paths map[string]*pathGate
}{paths: make(map[string]*pathGate)}

func pathKey(path string) string {
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}
	return path
}

// Count waiters before locking so removal cannot give a second caller a new
// gate while a reader or writer still owns (or is waiting for) the old one.
func acquire(path string, write bool) func() {
	key := pathKey(path)
	gates.Lock()
	gate := gates.paths[key]
	if gate == nil {
		gate = &pathGate{}
		gates.paths[key] = gate
	}
	gate.refs++
	gates.Unlock()
	if write {
		gate.mu.Lock()
	} else {
		gate.mu.RLock()
	}
	return func() {
		if write {
			gate.mu.Unlock()
		} else {
			gate.mu.RUnlock()
		}
		gates.Lock()
		gate.refs--
		if gate.refs == 0 {
			delete(gates.paths, key)
		}
		gates.Unlock()
	}
}

// ReadFile releases its file handle before letting a replacement start. JSON
// parsing and any subsequent user-file stats must happen outside this gate.
func ReadFile(path string) ([]byte, error) {
	release := acquire(path, false)
	defer release()
	return os.ReadFile(path)
}

// Replace publishes an already closed, flushed temporary file. It never
// removes or truncates the destination to work around a failed rename. The
// caller retains ownership of temporary cleanup and directory durability.
func Replace(temporary, destination string) error {
	release := acquire(destination, true)
	defer release()
	return replace(temporary, destination)
}
