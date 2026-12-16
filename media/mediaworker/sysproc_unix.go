//go:build unix && !linux

package mediaworker

import "syscall"

// fdInputPath: on non-Linux Unix, /dev/fd/N duplicates the descriptor.
// The worker targets Linux; this exists so development builds work.
const fdInputPath = "/dev/fd/3"

const openFlags = syscall.O_RDONLY | syscall.O_NONBLOCK

func sysProcAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }

func killGroup(pid int) error { return syscall.Kill(-pid, syscall.SIGKILL) }

// lowerGroupPriority sets the nice value of every thread in the process
// group pgid. PRIO_PGRP reaches threads the child started before the call
// too, and threads started later inherit it.
func lowerGroupPriority(pgid, nice int) error {
	return syscall.Setpriority(syscall.PRIO_PGRP, pgid, nice)
}
