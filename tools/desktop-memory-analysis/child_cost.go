//go:build ignore

// Measures what one child-process invocation costs, as the daemon pays it:
// CPU in the spawning process and CPU in all its descendants (for svn+ssh:
// filees-svn.exe plus the filees.exe ssh-exec tunnel). This process joins a
// job object, so the job's accounting includes every descendant even after
// it exits; descendants = job total - own times. Windows only.
//
// The command runs n times as given. Environment passes through, so a tunnel
// needs SVN_SSH and LC_ALL=C as the daemon sets them (pkg/client
// svnProcessEnvironment). A read-only command such as `info --url` sends the
// same request the daemon's HEAD poller sends.
//
//	go run tools/desktop-memory-analysis/child_cost.go 20 <filees-svn.exe> --version --quiet
//	go run tools/desktop-memory-analysis/child_cost.go 10 <filees-svn.exe> info --url svn+ssh://...
package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type jobAccounting struct {
	TotalUser, TotalKernel, PeriodUser, PeriodKernel int64
	PageFaults, TotalProcs, ActiveProcs, Terminated  uint32
}

func ownTimes() (user, kernel time.Duration) {
	var c, e, k, u windows.Filetime
	windows.GetProcessTimes(windows.CurrentProcess(), &c, &e, &k, &u)
	return time.Duration(u.Nanoseconds()), time.Duration(k.Nanoseconds())
}

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: child_cost <n> <program> [args...]")
		os.Exit(2)
	}
	n, err := strconv.Atoi(os.Args[1])
	if err != nil || n < 1 {
		fmt.Fprintln(os.Stderr, "n must be a positive integer")
		os.Exit(2)
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		panic(err)
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		panic(err)
	}
	jobTotal := func() time.Duration {
		var a jobAccounting
		if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation,
			uintptr(unsafe.Pointer(&a)), uint32(unsafe.Sizeof(a)), nil); err != nil {
			panic(err)
		}
		return time.Duration((a.TotalUser + a.TotalKernel) * 100)
	}
	j0 := jobTotal()
	u0, k0 := ownTimes()
	t0 := time.Now()
	fails := 0
	for i := 0; i < n; i++ {
		out, err := exec.Command(os.Args[2], os.Args[3:]...).CombinedOutput()
		if err != nil {
			fails++
			if fails == 1 {
				fmt.Fprintf(os.Stderr, "first failure: %v %.300s\n", err, out)
			}
		}
	}
	wall := time.Since(t0)
	j1 := jobTotal()
	u1, k1 := ownTimes()
	parent := (u1 - u0) + (k1 - k0)
	per := func(d time.Duration) time.Duration { return (d / time.Duration(n)).Round(100 * time.Microsecond) }
	fmt.Printf("n=%d fails=%d wall/call=%v parent/call=%v (user %v kernel %v) descendants/call=%v\n",
		n, fails, (wall / time.Duration(n)).Round(time.Millisecond), per(parent), per(u1-u0), per(k1-k0), per((j1-j0)-parent))
}
