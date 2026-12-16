package audiotranscode

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// confine kills the tool if the API process dies.
func confine(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}

// applyLimits sets resource limits and niceness on a started tool. The
// limits apply from the first instructions of the child's main loop; the only
// window before them is the dynamic loader.
func applyLimits(pid int, l limits) {
	set := func(res int, v uint64) { _ = unix.Prlimit(pid, res, &unix.Rlimit{Cur: v, Max: v}, nil) }
	set(unix.RLIMIT_AS, 2<<30)
	set(unix.RLIMIT_CORE, 0)
	set(unix.RLIMIT_NOFILE, 64)
	if l.cpuSeconds > 0 {
		set(unix.RLIMIT_CPU, l.cpuSeconds)
	}
	if l.fileBytes > 0 {
		set(unix.RLIMIT_FSIZE, l.fileBytes)
	}
	if l.nice != 0 {
		_ = unix.Setpriority(unix.PRIO_PROCESS, pid, l.nice)
	}
}
