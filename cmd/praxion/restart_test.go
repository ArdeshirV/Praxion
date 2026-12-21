package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSeparateProcessRestartContinuity(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".praxion"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "praxion")
	wd, _ := os.Getwd()
	repoRoot := filepath.Dir(filepath.Dir(wd))
	build := exec.Command("go", "build", "-o", bin, "praxion/cmd/praxion")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build praxion: %v\n%s", err, out)
	}
	child := func(args ...string) *exec.Cmd {
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(), "PRAXION_DIR="+root)
		cmd.Dir = root
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		return cmd
	}
	runOut := func(name string, args ...string) string {
		cmd := child(args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s failed: %v\n%s", name, err, out)
		}
		return string(out)
	}
	run := func(name string, args ...string) { runOut(name, args...) }
	run("init", "init")
	run("create-project", "project", "create", "--name", "restart-demo", "--objective", "demo")
	taskOut := runOut("create-task", "task", "create", "--project", "restart-demo", "--title", "partial-work",
		"--command", "sh -c 'echo x >> f.txt; sleep 3'", "--verify", "sh -c 'test -f f.txt'",
		"--workspace", ws, "--ready")
	taskID := firstToken(taskOut)
	cmdA := child("run", "--project", "restart-demo")
	if err := cmdA.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	if err := syscall.Kill(-cmdA.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_, _ = cmdA.Process.Wait()
	run("recover", "recover", "--project", "restart-demo")
	cmdB := child("run", "--project", "restart-demo")
	outB, errB := cmdB.CombinedOutput()
	if errB != nil {
		t.Fatalf("restarted process failed: %v\n%s", errB, outB)
	}
	insp := runOut("inspect", "task", "inspect", taskID)
	if !contains(insp, "COMPLETED") {
		t.Fatalf("task not completed across restart: %s", insp)
	}
	b, err := os.ReadFile(filepath.Join(ws, "f.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "x\n" {
		t.Fatalf("mutating command must not repeat across processes: %q", b)
	}
}

func firstToken(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestSeparateProcessWorkerDiesBeforeMutation: the executor is killed before
// the mutation completes. A new process must detect the missing executor,
// verify the workspace shows incomplete work, reset the task for reassignment,
// and run the mutation exactly once.
func TestSeparateProcessWorkerDiesBeforeMutation(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".praxion"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "praxion")
	wd, _ := os.Getwd()
	repoRoot := filepath.Dir(filepath.Dir(wd))
	build := exec.Command("go", "build", "-o", bin, "praxion/cmd/praxion")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build praxion: %v\n%s", err, out)
	}
	child := func(args ...string) *exec.Cmd {
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(), "PRAXION_DIR="+root)
		cmd.Dir = root
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		return cmd
	}
	runOut := func(name string, args ...string) string {
		cmd := child(args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s failed: %v\n%s", name, err, out)
		}
		return string(out)
	}
	run := func(name string, args ...string) { runOut(name, args...) }
	run("init", "init")
	run("create-project", "project", "create", "--name", "restart-demo2", "--objective", "demo")
	taskOut := runOut("create-task", "task", "create", "--project", "restart-demo2", "--title", "before-mutation",
		"--command", "sh -c 'sleep 2; echo done > g.txt'", "--verify", "sh -c 'test -f g.txt'",
		"--workspace", ws, "--ready")
	taskID := firstToken(taskOut)
	cmdA := child("run", "--project", "restart-demo2")
	if err := cmdA.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond) // kill during sleep, before mutation
	if err := syscall.Kill(-cmdA.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_, _ = cmdA.Process.Wait()
	run("recover", "recover", "--project", "restart-demo2")
	cmdB := child("run", "--project", "restart-demo2")
	outB, errB := cmdB.CombinedOutput()
	if errB != nil {
		t.Fatalf("restarted process failed: %v\n%s", errB, outB)
	}
	insp := runOut("inspect", "task", "inspect", taskID)
	if !contains(insp, "COMPLETED") {
		t.Fatalf("task not completed across restart: %s", insp)
	}
	b, err := os.ReadFile(filepath.Join(ws, "g.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "done\n" {
		t.Fatalf("mutation must run exactly once and complete: %q", b)
	}
}
