//go:build !windows

package telemetry

import "syscall"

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
