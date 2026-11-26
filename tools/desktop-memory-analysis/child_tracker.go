//go:build ignore

// Follows every process started under a running daemon (children and their
// descendants) for a fixed time and reports how many were started and how
// much CPU they used, grouped by executable, verb and flag names. Argument
// values (paths, URLs, hosts) are dropped, so the output carries no names of
// working copies or files. The daemon's own counters never include these
// short-lived processes. Read-only (PROCESS_QUERY_LIMITED_INFORMATION); the
// command line comes from NtQueryInformationProcess class 60. Processes that
// live under the polling interval (5 ms) can be missed. Windows only.
//
//	go run tools/desktop-memory-analysis/child_tracker.go <PID demona> 120
package main

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var ntQueryInformationProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtQueryInformationProcess")

// ticks returns a FILETIME in 100 ns units (not converted to the Unix epoch).
func ticks(f windows.Filetime) int64 { return int64(f.HighDateTime)<<32 | int64(f.LowDateTime) }

func times(h windows.Handle) (created, exited, cpu int64, ok bool) {
	var c, x, k, u windows.Filetime
	if windows.GetProcessTimes(h, &c, &x, &k, &u) != nil {
		return 0, 0, 0, false
	}
	return ticks(c), ticks(x), ticks(k) + ticks(u), true
}

func commandLine(h windows.Handle) string {
	buf := make([]byte, 65536)
	var n uint32
	if r, _, _ := ntQueryInformationProcess.Call(uintptr(h), 60, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&n))); r != 0 {
		return ""
	}
	return (*windows.NTUnicodeString)(unsafe.Pointer(&buf[0])).String()
}

// shape keeps the verb and flag names; every value is dropped.
func shape(exe, cmd string) string {
	fields := strings.Fields(cmd)
	if len(fields) > 0 {
		fields = fields[1:]
	}
	parts := []string{exe}
	for i, f := range fields {
		f = strings.Trim(f, `"`)
		switch {
		case f == "--":
			parts = append(parts, "-- …")
			return strings.Join(parts, " ")
		case strings.HasPrefix(f, "-"):
			parts = append(parts, strings.SplitN(f, "=", 2)[0])
		case i == 0 && !strings.ContainsAny(f, `\/:.@`):
			parts = append(parts, f) // verb
		}
	}
	return strings.Join(parts, " ")
}

type child struct {
	key     string
	h       windows.Handle
	created int64
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: child_tracker <pid> <seconds>")
		os.Exit(2)
	}
	root, err1 := strconv.Atoi(os.Args[1])
	secs, err2 := strconv.Atoi(os.Args[2])
	if err1 != nil || err2 != nil || secs < 1 {
		fmt.Fprintln(os.Stderr, "pid and seconds must be positive integers")
		os.Exit(2)
	}
	rh, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(root))
	if err != nil {
		panic(err)
	}
	rootCreated, _, _, _ := times(rh)
	start := time.Now()
	startTicks := start.UnixNano()/100 + 116444736000000000
	// A parent PID counts only while it belongs to a process created before
	// the child; this rejects reused PIDs of unrelated processes.
	parents := map[uint32]int64{uint32(root): rootCreated}
	seen := map[uint32]int64{}
	var children []child
	for end := start.Add(time.Duration(secs) * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
		if err != nil {
			panic(err)
		}
		var pe windows.ProcessEntry32
		pe.Size = uint32(unsafe.Sizeof(pe))
		for err = windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
			parentCreated, ok := parents[pe.ParentProcessID]
			if !ok {
				continue
			}
			h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pe.ProcessID)
			if err != nil {
				continue
			}
			created, _, _, ok := times(h)
			if !ok || created < parentCreated || seen[pe.ProcessID] == created {
				windows.CloseHandle(h)
				continue
			}
			seen[pe.ProcessID] = created
			parents[pe.ProcessID] = created
			if created < startTicks-10_000_000 { // already running: its CPU predates the window
				windows.CloseHandle(h)
				continue
			}
			children = append(children, child{key: shape(windows.UTF16ToString(pe.ExeFile[:]), commandLine(h)), h: h, created: created})
		}
		windows.CloseHandle(snap)
	}
	time.Sleep(3 * time.Second) // let the last children finish
	type total struct {
		n, running int
		cpu, life  int64
	}
	byKey := map[string]*total{}
	var all int64
	for _, c := range children {
		_, exited, cpu, ok := times(c.h)
		if !ok {
			continue
		}
		t := byKey[c.key]
		if t == nil {
			t = &total{}
			byKey[c.key] = t
		}
		t.n++
		t.cpu += cpu
		all += cpu
		if exited == 0 {
			t.running++
		} else {
			t.life += exited - c.created
		}
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return byKey[keys[i]].cpu > byKey[keys[j]].cpu })
	pct := func(cpu int64) float64 { return float64(cpu) / 1e5 / float64(secs) }
	fmt.Println("per_min\tcpu_ms_each\tlife_ms\tcore_pct\tshape")
	for _, k := range keys {
		t := byKey[k]
		life := 0.0
		if t.n > t.running {
			life = float64(t.life) / 1e4 / float64(t.n-t.running)
		}
		fmt.Printf("%.1f\t%.1f\t%.0f\t%.2f\t%s\n", float64(t.n)*60/float64(secs), float64(t.cpu)/1e4/float64(t.n), life, pct(t.cpu), k)
	}
	fmt.Printf("total\t\t\t%.2f\t%d processes in %d s\n", pct(all), len(children), secs)
}
