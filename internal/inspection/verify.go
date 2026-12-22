package inspection

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// VerificationResult is the outcome of running an allow-listed verification
// command in a workspace.
type VerificationResult struct {
	Command    string `json:"command"`
	ExitCode   int    `json:"exit_code"`
	Passed     bool   `json:"passed"`
	TimedOut   bool   `json:"timed_out"`
	Output     string `json:"output"` // bounded excerpt (tail)
	DurationMS int64  `json:"duration_ms"`
}

// allowedVerification maps a deterministic verification command to its argv.
// Only these commands may be executed; arbitrary strings are rejected.
var allowedVerification = map[string][]string{
	"go test ./...":  {"go", "test", "./..."},
	"go build ./...": {"go", "build", "./..."},
	"make test":      {"make", "test"},
}

// Verify runs a suggested verification command (from Report.VerificationCommands)
// in root with a bounded timeout and bounded output. The command must be one
// of the deterministic allow-listed suggestions; anything else is rejected.
func Verify(ctx context.Context, root, command string, timeout time.Duration) (VerificationResult, error) {
	argv, ok := allowedVerification[strings.TrimSpace(command)]
	if !ok {
		return VerificationResult{}, fmt.Errorf("verification command %q is not allowed", command)
	}
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	cmd := exec.CommandContext(cctx, argv[0], argv[1:]...)
	cmd.Dir = root
	cmd.Env = verificationEnvironment()
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	res := VerificationResult{Command: command, DurationMS: time.Since(start).Milliseconds()}
	res.Output = tailExcerpt(string(out), 2000)
	if cctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		res.ExitCode = -1
		return res, nil
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			res.ExitCode = ee.ExitCode()
		} else {
			res.ExitCode = -1
			res.Output = tailExcerpt(res.Output+"\n"+err.Error(), 2000)
		}
		return res, nil
	}
	res.ExitCode = 0
	res.Passed = true
	return res, nil
}

func tailExcerpt(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return "…" + s[len(s)-max:]
}

// verificationEnvironment returns the minimal environment for allow-listed
// verification commands: provider credentials and other host secrets must not
// reach workspace-controlled build/test processes or their captured output.
func verificationEnvironment() []string {
	var env []string
	for _, name := range []string{"PATH", "HOME", "TMPDIR"} {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return env
}
