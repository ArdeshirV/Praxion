//go:build windows

package engine

import (
	"os/exec"
	"strings"
)

// alive is best-effort on Windows: tasklist is queried for the pid.
func alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	out, err := exec.Command("tasklist", "/FI", "PID eq "+itoa(pid), "/NH").Output()
	if err != nil {
		return true // cannot determine: assume alive, never force-requeue
	}
	return strings.Contains(string(out), itoa(pid))
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b [20]byte
	pos := len(b)
	for i > 0 {
		pos--
		b[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(b[pos:])
}
