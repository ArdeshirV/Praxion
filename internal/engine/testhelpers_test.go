package engine

import "os"

func aliveTestHost() string {
	h, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return h
}

func osGetpid() int { return os.Getpid() }

func osReadFile(p string) ([]byte, error) { return os.ReadFile(p) }
