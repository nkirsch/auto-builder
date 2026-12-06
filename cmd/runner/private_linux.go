package main

import "syscall"

// private keeps the agent, which runs as the same user, from reading this
// process's environment or memory (RUN_TOKEN) through /proc or ptrace.
func private() error {
	const prSetDumpable = 4
	if _, _, errno := syscall.Syscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0); errno != 0 {
		return errno
	}
	return nil
}
