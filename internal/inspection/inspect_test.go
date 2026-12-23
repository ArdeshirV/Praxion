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

func TestMarkerScanSkipsDocsAndTests(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"go.mod":       "module demo\n\ngo 1.24\n",
		"main.go":      "package main\n// TODO: real source marker\nfunc main() {}\n",
		"main_test.go": "package main\n// TODO: test fixture marker\n",
		"CHANGELOG.md": "TODO in release prose\n",
		"config.yaml":  "# TODO in config prose\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := Inspect(root, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Markers) != 1 || rep.Markers[0].File != "main.go" {
		t.Fatalf("markers=%v (only product source markers expected)", rep.Markers)
	}
}

func TestMarkerMustBeInComment(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := "package demo\n" +
		"var kinds = []string{\"TODO\", \"FIXME\"}\n" +
		"// TODO: real comment marker\n" +
		"var s = \"FIXME inside string\"\n"
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := Inspect(root, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Markers) != 1 || rep.Markers[0].Kind != "TODO" {
		t.Fatalf("only comment markers should be reported: %+v", rep.Markers)
	}
}

func TestMarkerInsideQuotedStringNotReported(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := "package demo\n" +
		"var url = \"http://example.com/TODO\"\n" +
		"var tag = \"#FIXME\"\n" +
		"var kinds = []string{\"TODO\", \"FIXME\"}\n" +
		"// TODO: real comment\n"
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := Inspect(root, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Markers) != 1 || rep.Markers[0].Kind != "TODO" || rep.Markers[0].Line != 5 {
		t.Fatalf("markers inside strings must not be reported: %+v", rep.Markers)
	}
}

func TestMarkerInsideMultilineRawStringNotReported(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := "package demo\n" +
		"var doc = `line one\n" +
		"// TODO inside raw string\n" +
		"FIXME inside raw string\n" +
		"`\n" +
		"// TODO: real comment\n"
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := Inspect(root, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Markers) != 1 || rep.Markers[0].Line != 6 {
		t.Fatalf("multiline raw string markers must be ignored: %+v", rep.Markers)
	}
}

func TestMarkerInProseCommentNotReported(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := "package demo\n" +
		"// Marker is a TODO/FIXME/HACK/XXX marker found in source.\n" +
		"// TODO: real comment marker\n" +
		"// TODO later\n"
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := Inspect(root, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Markers) != 2 {
		t.Fatalf("prose mentions must not be reported; got %+v", rep.Markers)
	}
	for _, m := range rep.Markers {
		if m.Line == 2 {
			t.Fatalf("marker inside prose comment must be ignored: %+v", m)
		}
	}
}
