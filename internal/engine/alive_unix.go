//go:build !windows

package engine

import "syscall"

// alive reports whether a process id is currently running (signal 0 probe).
func alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}
