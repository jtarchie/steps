//go:build windows

package telemetry

// ponytail: no rusage on windows, so no CPU series there; add GetProcessTimes if a windows daemon needs it.
const (
	cpuSelf     = 0
	cpuChildren = 1
)

func cpuTimes(int) (user, system float64, ok bool) { return 0, 0, false }
