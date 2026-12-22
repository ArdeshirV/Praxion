package harness

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHelperProcess(t *testing.T) {
	args := os.Args
	if len(args) < 3 || args[len(args)-2] != "--" {
		return
	}
	switch args[len(args)-1] {
	case "success":
		cwd, err := os.Getwd()
		if err != nil {
			os.Exit(2)
		}
		fmt.Fprintln(os.Stdout, cwd)
		fmt.Fprintln(os.Stderr, "stderr")
		if os.Getenv("HARNESS_SECRET") != "" {
			os.Exit(3)
		}
	case "nonzero":
		fmt.Fprint(os.Stderr, "failure")
		os.Exit(7)
	case "timeout":
		fmt.Fprint(os.Stdout, "started")
		time.Sleep(30 * time.Second)
	case "tree":
		child := exec.Command(args[0], "-test.run=^TestHelperProcess$", "--", "timeout")
		if err := child.Start(); err != nil {
			os.Exit(5)
		}
		fmt.Fprint(os.Stdout, child.Process.Pid)
		time.Sleep(30 * time.Second)
	case "cap":
		fmt.Fprint(os.Stdout, strings.Repeat("x", outputLimit))
		fmt.Fprint(os.Stderr, strings.Repeat("y", outputLimit*4))
	default:
		os.Exit(4)
	}
	os.Exit(0)
}

func helperPackage(t *testing.T, mode string) Package {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Package{
		Command:        []string{exe, "-test.run=^TestHelperProcess$", "--", mode},
		Workspace:      t.TempDir(),
		TimeoutSeconds: 10,
	}
}

func TestLocalSuccess(t *testing.T) {
	t.Setenv("HARNESS_SECRET", "must-not-inherit")
	pkg := helperPackage(t, "success")
	r := (Local{}).Run(context.Background(), pkg)
	if r.ExitCode != 0 || r.Error != "" || r.Truncated || !strings.Contains(r.Output, pkg.Workspace) || !strings.Contains(r.Output, "stderr") {
		t.Fatalf("unexpected result: %+v", r)
	}
	if r.StartedAt.IsZero() || r.FinishedAt.Before(r.StartedAt) {
		t.Fatalf("invalid timestamps: %+v", r)
	}
}

func TestLocalNonzero(t *testing.T) {
	r := (Local{}).Run(context.Background(), helperPackage(t, "nonzero"))
	if r.ExitCode != 7 || r.Error == "" || !strings.Contains(r.Output, "failure") {
		t.Fatalf("unexpected result: %+v", r)
	}
}

func TestLocalTimeout(t *testing.T) {
	pkg := helperPackage(t, "timeout")
	pkg.TimeoutSeconds = 1
	r := (Local{}).Run(context.Background(), pkg)
	if r.ExitCode == 0 || r.Error != context.DeadlineExceeded.Error() || !strings.Contains(r.Output, "started") {
		t.Fatalf("unexpected result: %+v", r)
	}
	if r.FinishedAt.Sub(r.StartedAt) > 5*time.Second {
		t.Fatal("timeout did not terminate promptly")
	}
}

func TestLocalOutputCap(t *testing.T) {
	r := (Local{}).Run(context.Background(), helperPackage(t, "cap"))
	if r.ExitCode != 0 || r.Error != "" || !r.Truncated || len(r.Output) != outputLimit {
		t.Fatalf("exit=%d error=%q truncated=%v bytes=%d", r.ExitCode, r.Error, r.Truncated, len(r.Output))
	}
}

func TestLocalCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := (Local{}).Run(ctx, helperPackage(t, "timeout"))
	if r.ExitCode != -1 || r.Error != context.Canceled.Error() {
		t.Fatalf("unexpected result: %+v", r)
	}
}

func TestLocalValidationAndStartFailure(t *testing.T) {
	pkg := helperPackage(t, "success")
	for _, invalid := range []Package{
		{},
		{Command: []string{""}, Workspace: pkg.Workspace, TimeoutSeconds: 1},
		{Command: pkg.Command, TimeoutSeconds: 1},
		{Command: pkg.Command, Workspace: pkg.Workspace},
		{Command: pkg.Command, Workspace: pkg.Workspace, TimeoutSeconds: -1},
		{Command: []string{pkg.Workspace + "/missing"}, Workspace: pkg.Workspace, TimeoutSeconds: 1},
	} {
		r := (Local{}).Run(context.Background(), invalid)
		if r.ExitCode != -1 || r.Error == "" || r.FinishedAt.Before(r.StartedAt) {
			t.Fatalf("unexpected result: %+v", r)
		}
	}
}

func TestBoundedOutputConcurrent(t *testing.T) {
	w := &boundedOutput{}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := []byte(strings.Repeat("x", outputLimit))
			if n, err := w.Write(p); n != len(p) || err != nil {
				t.Errorf("write=%d error=%v", n, err)
			}
		}()
	}
	wg.Wait()
	output, truncated := w.snapshot()
	if len(output) != outputLimit || !truncated {
		t.Fatalf("bytes=%d truncated=%v", len(output), truncated)
	}
}
