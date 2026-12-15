//go:build unix

package shell

import (
	"os"
	"syscall"
)

// readyByte reads one byte if r holds one now, never waiting: no deadline, which a stall between setting it and reading can expire with the byte already there. The descriptor is set non-blocking here rather than trusted to be: os.Pipe leaves it blocking when the poller will not take it.
func readyByte(r *os.File) bool {
	raw, err := r.SyscallConn()
	if err != nil {
		return false
	}

	n := 0
	_ = raw.Control(func(fd uintptr) {
		if syscall.SetNonblock(int(fd), true) != nil {
			return
		}

		var b [1]byte
		n, _ = syscall.Read(int(fd), b[:]) // EAGAIN: no byte
	})

	return n == 1
}
