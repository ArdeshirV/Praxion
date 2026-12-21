// Package harness executes local processes. It does not provide a sandbox.
package harness

import (
	"context"
	"os"
	"os/exec"
	"sync"
	"time"
)

const outputLimit = 64 * 1024

type Package struct {
	ID             string
	Command        []string
	Workspace      string
	TimeoutSeconds int
}

type Result struct {
	ExitCode   int
	Output     string
	Error      string
	StartedAt  time.Time
	FinishedAt time.Time
	Truncated  bool
}

type Harness interface {
	Capabilities() []string
	Run(context.Context, Package) Result
}

type Local struct{}

var _ Harness = Local{}

func (Local) Capabilities() []string {
	return []string{"local-process", "argv", "workspace", "timeout", "cancellation", "bounded-output"}
}

func (Local) Run(ctx context.Context, pkg Package) (result Result) {
	result.ExitCode = -1
	result.StartedAt = time.Now()
	defer func() { result.FinishedAt = time.Now() }()
	if len(pkg.Command) == 0 || pkg.Command[0] == "" {
		result.Error = "command must contain a nonempty executable"
		return
	}
	if pkg.Workspace == "" {
		result.Error = "workspace must be nonempty"
		return
	}
	if pkg.TimeoutSeconds <= 0 || int64(pkg.TimeoutSeconds) > int64((1<<63-1)/time.Second) {
		result.Error = "timeout must be positive and fit in time.Duration"
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(pkg.TimeoutSeconds)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, pkg.Command[0], pkg.Command[1:]...)
	cmd.Dir = pkg.Workspace
	cmd.Env = minimalEnvironment()
	output := &boundedOutput{}
	cmd.Stdout, cmd.Stderr = output, output
	// Bound waiting on pipes inherited by descendants after the process exits.
	cmd.WaitDelay = time.Second
	configureProcess(cmd)
	err := cmd.Run()
	result.Output, result.Truncated = output.snapshot()
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		result.Error = err.Error()
	}
	return
}

func minimalEnvironment() []string {
	env := make([]string, 0, 3)
	for _, name := range []string{"PATH", "HOME", "TMPDIR"} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	return env
}

type boundedOutput struct {
	mu        sync.Mutex
	data      []byte
	truncated bool
}

func (w *boundedOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	remaining := outputLimit - len(w.data)
	if len(p) > remaining {
		p = p[:remaining]
		w.truncated = true
	}
	w.data = append(w.data, p...)
	return n, nil
}

func (w *boundedOutput) snapshot() (string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.data), w.truncated
}
