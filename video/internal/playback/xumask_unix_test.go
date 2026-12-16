//go:build unix

package playback

import "syscall"

func umaskSet(m int) int { return syscall.Umask(m) }
