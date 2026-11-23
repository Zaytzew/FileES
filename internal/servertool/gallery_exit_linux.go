package servertool

import (
	"errors"
	"golang.org/x/sys/unix"
)

func galleryExitNotice(pid int) <-chan error {
	c := make(chan error, 1)
	go func() {
		var info unix.Siginfo
		for {
			e := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
			if !errors.Is(e, unix.EINTR) {
				c <- e
				return
			}
		}
	}()
	return c
}
