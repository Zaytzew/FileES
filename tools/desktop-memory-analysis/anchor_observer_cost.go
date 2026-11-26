//go:build ignore

// Measures what one round of the daemon's per-anchor observer costs on this
// machine, read-only: the filepath.WalkDir pass of every attached anchor root
// (as anchorLocalStateBatch walks it) and the decode of every
// .filees/anchor-tree.json (as loadAnchorRemoteTreeAt decodes it). No helper,
// no SVN, no writes. Compare "other ops" and bytes per round with the daemon's
// I/O counters to see how often the daemon repeats the round.
//
//	go run tools/desktop-memory-analysis/anchor_observer_cost.go %USERPROFILE%\.local\share\filees\repository-lifecycle.json
package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type ioCounters struct{ ReadOps, WriteOps, OtherOps, ReadBytes, WriteBytes, OtherBytes uint64 }

var getProcessIoCounters = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessIoCounters")

func ioNow() ioCounters {
	var c ioCounters
	getProcessIoCounters.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&c)))
	return c
}

func cpuNow() (user, kernel time.Duration) {
	var c, e, k, u windows.Filetime
	windows.GetProcessTimes(windows.CurrentProcess(), &c, &e, &k, &u)
	return time.Duration(u.Nanoseconds()), time.Duration(k.Nanoseconds())
}

type node struct {
	Path     string
	Kind     string
	Size     int64
	Identity string `json:"identity"`
}

type tree struct {
	Projection string          `json:"projection,omitempty"`
	Schema     string          `json:"schema"`
	Operation  string          `json:"operation"`
	URL        string          `json:"url"`
	Root       json.RawMessage `json:"root"`
	Revision   int64           `json:"revision"`
	Nodes      []node          `json:"nodes"`
}

func measure(label string, work func() string) {
	io0 := ioNow()
	u0, k0 := cpuNow()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	t0 := time.Now()
	detail := work()
	wall := time.Since(t0)
	runtime.ReadMemStats(&m1)
	u1, k1 := cpuNow()
	io1 := ioNow()
	fmt.Printf("%-12s wall=%v user=%v kernel=%v otherOps=%d otherMB=%.1f readMB=%.1f allocMB=%.0f  %s\n",
		label, wall.Round(time.Millisecond), (u1 - u0).Round(time.Millisecond), (k1 - k0).Round(time.Millisecond),
		io1.OtherOps-io0.OtherOps, float64(io1.OtherBytes-io0.OtherBytes)/1e6, float64(io1.ReadBytes-io0.ReadBytes)/1e6,
		float64(m1.TotalAlloc-m0.TotalAlloc)/1e6, detail)
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: anchor_observer_cost <repository-lifecycle.json>")
		os.Exit(2)
	}
	raw, err := os.ReadFile(os.Args[1])
	if err != nil {
		panic(err)
	}
	var doc struct {
		Records []struct {
			State     string `json:"state"`
			Anchor    bool   `json:"anchor"`
			LocalPath string `json:"local_path"`
		} `json:"records"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		panic(err)
	}
	var roots []string
	for _, r := range doc.Records {
		if r.State == "attached" && r.Anchor {
			roots = append(roots, r.LocalPath)
		}
	}
	measure("walk", func() string {
		entries := 0
		for _, root := range roots {
			filepath.WalkDir(root, func(_ string, e fs.DirEntry, err error) error {
				if err == nil && e.IsDir() && (e.Name() == ".svn" || e.Name() == ".filees") {
					return filepath.SkipDir
				}
				if err == nil && !e.IsDir() {
					e.Info()
				}
				entries++
				return nil
			})
		}
		return fmt.Sprintf("roots=%d entries=%d", len(roots), entries)
	})
	measure("tree-decode", func() string {
		trees, nodes := 0, 0
		for _, root := range roots {
			f, err := os.Open(filepath.Join(root, ".filees", "anchor-tree.json"))
			if err != nil {
				continue
			}
			d := json.NewDecoder(f)
			d.DisallowUnknownFields()
			var t tree
			if d.Decode(&t) == nil {
				trees++
				nodes += len(t.Nodes)
			}
			f.Close()
		}
		return fmt.Sprintf("trees=%d nodes=%d", trees, nodes)
	})
}
