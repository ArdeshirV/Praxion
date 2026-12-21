package inspection

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyAllowListAndFailure(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module d\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package d\n\nfunc A() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a_test.go"), []byte("package d\n\nimport \"testing\"\n\nfunc TestA(t *testing.T){ if A()!=2 { t.Fatal(\"bad\") } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// disallowed command rejected
	if _, err := Verify(context.Background(), dir, "rm -rf /", 0); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("expected allow-list rejection, got %v", err)
	}
	res, err := Verify(context.Background(), dir, "go test ./...", 0)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if res.Passed || res.ExitCode == 0 || !strings.Contains(res.Output, "bad") {
		t.Fatalf("expected failing verification with output, got %+v", res)
	}
}
