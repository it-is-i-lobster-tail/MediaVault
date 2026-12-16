//go:build !linux

package audiotranscode

import (
	"os/exec"

	"golang.org/x/sys/unix"
)

func confine(*exec.Cmd) {}

// applyLimits only renices off Linux (development platforms).
func applyLimits(pid int, l limits) {
	if l.nice != 0 {
		_ = unix.Setpriority(unix.PRIO_PROCESS, pid, l.nice)
	}
}
