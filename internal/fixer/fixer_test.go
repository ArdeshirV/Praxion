package fixer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestApplyRejectsEscapesAndReverts(t *testing.T) {
	root := t.TempDir()
	out := t.TempDir()
	_ = os.WriteFile(filepath.Join(out, "outside.txt"), []byte("keep"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "a.go"), []byte("package d\n"), 0o644)
	// absolute path rejected
	if _, _, err := Apply(root, []Edit{{Path: filepath.Join(out, "outside.txt"), Content: "x"}}, DefaultLimits()); err == nil {
		t.Fatal("absolute path must be rejected")
	}
	// traversal rejected
	if _, _, err := Apply(root, []Edit{{Path: "../outside.txt", Content: "x"}}, DefaultLimits()); err == nil {
		t.Fatal("traversal must be rejected")
	}
	// missing target rejected
	if _, _, err := Apply(root, []Edit{{Path: "missing.go", Content: "x"}}, DefaultLimits()); err == nil {
		t.Fatal("missing target must be rejected")
	}
	// binary content rejected
	if _, _, err := Apply(root, []Edit{{Path: "a.go", Content: "a\x00b"}}, DefaultLimits()); err == nil {
		t.Fatal("binary content must be rejected")
	}
	// valid edit + revert restores original
	revert, changed, err := Apply(root, []Edit{{Path: "a.go", Content: "package d\n// changed\n"}}, DefaultLimits())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(changed) != 1 {
		t.Fatalf("changed=%v", changed)
	}
	got, _ := os.ReadFile(filepath.Join(root, "a.go"))
	if !strings.Contains(string(got), "changed") {
		t.Fatal("edit not applied")
	}
	if err := revert(); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(filepath.Join(root, "a.go"))
	if string(got) != "package d\n" {
		t.Fatalf("revert failed: %q", got)
	}
}

func TestApplyRejectsTestFileEdits(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "a_test.go"), []byte("package d\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(root, "testdata"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "testdata", "x.go"), []byte("package x\n"), 0o644)
	if _, _, err := Apply(root, []Edit{{Path: "a_test.go", Content: "package d\n// weakened\n"}}, DefaultLimits()); err == nil {
		t.Fatal("editing a test file must be rejected")
	}
	if _, _, err := Apply(root, []Edit{{Path: "testdata/x.go", Content: "package x\n"}}, DefaultLimits()); err == nil {
		t.Fatal("editing testdata must be rejected")
	}
}
