//go:build !linux

package edgetest

import "os/exec"

// start starts cmd. Only Linux has a parent-death signal, so elsewhere a
// test binary killed by -timeout can leave its children running.
func start(cmd *exec.Cmd) error { return cmd.Start() }

// removeStaleRuns leaves earlier runs' directories: without a reliable
// liveness check there is no safe way to tell them from a live run's.
func removeStaleRuns(string) {}
