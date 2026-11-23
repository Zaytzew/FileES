package servertool

import (
	"errors"
	"golang.org/x/sys/unix"
)

func galleryExitNotice(pid int) <-chan error {
	c := make(chan error, 1)
	k, e := unix.Kqueue()
	if e != nil {
		c <- e
		return c
	}
	unix.CloseOnExec(k)
	changes := []unix.Kevent_t{{Ident: uint64(pid), Filter: unix.EVFILT_PROC, Flags: unix.EV_ADD | unix.EV_ONESHOT, Fflags: unix.NOTE_EXIT}}
	go func() {
		defer unix.Close(k)
		var events [1]unix.Kevent_t
		for {
			n, e := unix.Kevent(k, changes, events[:], nil)
			if errors.Is(e, unix.EINTR) {
				continue
			}
			if e == nil && n == 1 && events[0].Flags&unix.EV_ERROR != 0 {
				e = unix.Errno(events[0].Data)
			}
			if errors.Is(e, unix.ESRCH) {
				e = nil
			} // exited before registration, not yet reaped
			c <- e
			return
		}
	}()
	return c
}
