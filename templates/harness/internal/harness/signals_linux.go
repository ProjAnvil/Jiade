//go:build linux

package harness

import "golang.org/x/sys/unix"

// suspendProcess freezes a running child without stopping the HTTP service.
func suspendProcess(pid int) error { return unix.Kill(pid, unix.SIGSTOP) }

// resumeProcess continues a frozen child.
func resumeProcess(pid int) error { return unix.Kill(pid, unix.SIGCONT) }
