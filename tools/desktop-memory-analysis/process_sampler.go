//go:build ignore

// Samples another process's CPU and I/O counters at a fixed interval and
// prints one CSV row per interval: elapsed ms, "other" I/O operations, read
// operations, read bytes, write bytes, kernel and user CPU in microseconds.
// Read-only (PROCESS_QUERY_LIMITED_INFORMATION). 100 ms rows show rhythms
// (per-tick work, one-minute waves) that 10 s averages hide. Windows charges
// CPU in 15.6 ms ticks, so a single row's CPU is quantized: average many rows.
// Windows only.
//
//	go run tools/desktop-memory-analysis/process_sampler.go <pid> 100 1500 > daemon.csv
package main

import (
	"fmt"
	"os"
	"strconv"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type ioCounters struct{ ReadOps, WriteOps, OtherOps, ReadBytes, WriteBytes, OtherBytes uint64 }

var getProcessIoCounters = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessIoCounters")

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: process_sampler <pid> <interval_ms> <count>")
		os.Exit(2)
	}
	pid, err1 := strconv.Atoi(os.Args[1])
	interval, err2 := strconv.Atoi(os.Args[2])
	count, err3 := strconv.Atoi(os.Args[3])
	if err1 != nil || err2 != nil || err3 != nil || interval < 1 || count < 1 {
		fmt.Fprintln(os.Stderr, "pid, interval_ms and count must be positive integers")
		os.Exit(2)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		panic(err)
	}
	defer windows.CloseHandle(h)
	read := func() (ioCounters, int64, int64) {
		var c ioCounters
		if r, _, err := getProcessIoCounters.Call(uintptr(h), uintptr(unsafe.Pointer(&c))); r == 0 {
			panic(err)
		}
		var created, exited, kernel, user windows.Filetime
		if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
			panic(err)
		}
		return c, kernel.Nanoseconds() / 1000, user.Nanoseconds() / 1000
	}
	c0, k0, u0 := read()
	start := time.Now()
	next := start
	fmt.Println("t_ms,other_ops,read_ops,read_bytes,write_bytes,kernel_us,user_us")
	for i := 0; i < count; i++ {
		next = next.Add(time.Duration(interval) * time.Millisecond)
		time.Sleep(time.Until(next))
		c, k, u := read()
		fmt.Printf("%d,%d,%d,%d,%d,%d,%d\n", time.Since(start).Milliseconds(), c.OtherOps-c0.OtherOps, c.ReadOps-c0.ReadOps,
			c.ReadBytes-c0.ReadBytes, c.WriteBytes-c0.WriteBytes, k-k0, u-u0)
		c0, k0, u0 = c, k, u
	}
}
