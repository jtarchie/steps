//go:build !windows

package telemetry

import (
	"os"
	"runtime"
	"syscall"
)

const (
	cpuSelf     = syscall.RUSAGE_SELF
	cpuChildren = syscall.RUSAGE_CHILDREN
)

func cpuTimes(who int) (user, system float64, ok bool) {
	var usage syscall.Rusage
	if syscall.Getrusage(who, &usage) != nil {
		return 0, 0, false
	}

	return float64(usage.Utime.Sec) + float64(usage.Utime.Usec)/1e6, float64(usage.Stime.Sec) + float64(usage.Stime.Usec)/1e6, true
}

// peakMemory is the child's high-water resident set in bytes: Linux counts Maxrss in kilobytes, macOS in bytes.
func peakMemory(state *os.ProcessState) (int64, bool) {
	usage, ok := state.SysUsage().(*syscall.Rusage)
	if !ok {
		return 0, false
	}

	peak := int64(usage.Maxrss) //nolint:unconvert // int32 on 32-bit linux
	if runtime.GOOS != "darwin" {
		peak *= 1024
	}

	return peak, true
}

// openFiles counts the descriptors this process holds, less the one the listing itself opens. /dev/fd is the same view on macOS and Linux.
func openFiles() (int64, bool) {
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		return 0, false
	}

	return int64(len(entries)) - 1, true
}
