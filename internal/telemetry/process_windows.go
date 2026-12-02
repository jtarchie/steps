//go:build windows

package telemetry

import "os"

// ponytail: no rusage, RSS or descriptor count on windows, so those series are absent there; add GetProcessTimes and a handle count if a windows daemon needs them.
const (
	cpuSelf     = 0
	cpuChildren = 1
)

func cpuTimes(int) (user, system float64, ok bool) { return 0, 0, false }

func peakMemory(*os.ProcessState) (int64, bool) { return 0, false }

func openFiles() (int64, bool) { return 0, false }
