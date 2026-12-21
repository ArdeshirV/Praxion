package inspection

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInspectFindsBuildFilesMarkersAndSecretsSkipped(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "a.go"), []byte("package pkg\n\n// TODO: handle nil\nfunc A() {}\n// FIXME: wrong\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("SECRET=value\nTODO: do not leak\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "node_modules", "x.go"), []byte("// TODO: irrelevant\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := Inspect(root, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.BuildFiles) != 1 || rep.BuildFiles[0] != "go.mod" {
		t.Fatalf("build files=%v", rep.BuildFiles)
	}
	if len(rep.Markers) != 2 {
		t.Fatalf("markers=%v (must skip .env and node_modules)", rep.Markers)
	}
	if !strings.Contains(rep.Observations(), "FIXME") || strings.Contains(rep.Observations(), "SECRET") {
		t.Fatalf("observations leak or miss markers:\n%s", rep.Observations())
	}
	foundNoTests := false
	for _, f := range rep.Findings {
		if f.Category == "testing" && strings.Contains(f.Title, "no tests") {
			foundNoTests = true
		}
	}
	if !foundNoTests {
		t.Fatalf("expected no-tests finding: %+v", rep.Findings)
	}
}
