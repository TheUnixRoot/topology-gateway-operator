package load

import (
	"syscall"
	"time"
)

// sleep uses the timer of the kernel. Those of the Go runtime wait in epoll, which counts in milliseconds: every request would
// leave half a millisecond late on average.
func sleep(d time.Duration) {
	t := syscall.NsecToTimespec(int64(d))
	_ = syscall.Nanosleep(&t, nil)
}
