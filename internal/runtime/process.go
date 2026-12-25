package relayruntime

import "time"

// ProcessAlive reports a point-in-time observation, not process ownership.
func ProcessAlive(pid int) bool {
	return processAlive(pid)
}

func TerminateProcess(pid int, grace time.Duration) error {
	return terminateProcess(pid, grace)
}
