//go:build linux

package mediaworker

import "syscall"

// fdInputPath is how a child reaches the input file passed as fd 3.
// Opening the /proc magic link re-opens the same inode with a fresh file
// description (own offset), so ffmpeg can seek freely, and it involves no
// second path resolution inside the media root.
const fdInputPath = "/proc/self/fd/3"

// openFlags opens inputs non-blocking so a FIFO swapped in after the Stat
// cannot hang the worker; regular files ignore O_NONBLOCK.
const openFlags = syscall.O_RDONLY | syscall.O_NONBLOCK

func sysProcAttr() *syscall.SysProcAttr {
	// Own process group so a timeout kills ffmpeg and anything it spawned;
	// Pdeathsig so children die with the worker.
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}

func killGroup(pid int) error { return syscall.Kill(-pid, syscall.SIGKILL) }

// lowerGroupPriority sets the nice value of every thread in the process
// group pgid. PRIO_PGRP reaches threads the child started before the call
// too (Linux applies it per thread), and threads started later inherit it.
func lowerGroupPriority(pgid, nice int) error {
	return syscall.Setpriority(syscall.PRIO_PGRP, pgid, nice)
}
