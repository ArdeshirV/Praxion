package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSkill(t *testing.T, root, dir, content string) string {
	t.Helper()
	p := filepath.Join(root, dir)
	if err := os.MkdirAll(filepath.Join(p, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "scripts", "run.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseAndValidate(t *testing.T) {
	content := `---
name: go-testing
description: Run focused Go tests and capture evidence
version: 1.2.0
---
# Go Testing

Use go test with -run filters.
`
	meta, body, err := Parse(content)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Name != "go-testing" || meta.Version != "1.2.0" || !strings.Contains(meta.Description, "focused Go tests") {
		t.Fatalf("meta=%+v", meta)
	}
	if !strings.Contains(body, "go test") {
		t.Fatalf("body=%q", body)
	}
}

func TestFoldedDescriptionAndQuotes(t *testing.T) {
	content := "---\nname: \"my-skill\"\ndescription: first line\n  second line\nversion: 0.1.0\n---\nbody\n"
	meta, _, err := Parse(content)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Name != "my-skill" || meta.Description != "first line second line" {
		t.Fatalf("meta=%+v", meta)
	}
}

func TestInvalidFrontmatterRejected(t *testing.T) {
	cases := []struct{ name, content string }{
		{"no frontmatter", "just text"},
		{"unterminated", "---\nname: x\ndescription: y\n"},
		{"missing name", "---\ndescription: y\n---\nbody"},
		{"missing description", "---\nname: x\n---\nbody"},
		{"unsupported key", "---\nname: x\ndescription: y\nauthor: me\n---\nbody"},
		{"bad line", "---\nname x\ndescription: y\n---\nbody"},
	}
	for _, c := range cases {
		if _, _, err := Parse(c.content); err == nil {
			t.Errorf("%s: expected error", c.name)
		}
	}
}

func TestNameValidation(t *testing.T) {
	valid := []string{"a", "go-testing", "skill-1", "a-b-c"}
	invalid := []string{"Good", "with space", "with_underscore", "-lead", "trail-", "double--dash", "UPPER", ""}
	for _, v := range valid {
		if !ValidName(v) {
			t.Errorf("expected valid: %q", v)
		}
	}
	for _, v := range invalid {
		if ValidName(v) {
			t.Errorf("expected invalid: %q", v)
		}
	}
}

func TestDiscoverAndFind(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "go-testing", "---\nname: go-testing\ndescription: Go tests\n---\nbody one\n")
	writeSkill(t, root, "review", "---\nname: review\ndescription: Independent review\nversion: 1.0.0\n---\nbody two\n")
	// invalid one is reported but does not break discovery
	writeSkill(t, root, "Bad_Dir", "---\nname: Bad_Name\ndescription: nope\n---\nx\n")
	// directory without SKILL.md is ignored
	if err := os.MkdirAll(filepath.Join(root, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	metas, errs := Discover(root)
	if len(metas) != 2 {
		t.Fatalf("metas=%+v errs=%v", metas, errs)
	}
	if len(errs) != 1 {
		t.Fatalf("expected one validation error, got %v", errs)
	}
	if metas[0].Name != "go-testing" || metas[1].Name != "review" {
		t.Fatalf("order/names: %+v", metas)
	}

	sk, err := Find("go-testing", root)
	if err != nil {
		t.Fatal(err)
	}
	if sk.Body == "" || len(sk.Scripts) != 1 || sk.Scripts[0] != "run.sh" {
		t.Fatalf("skill=%+v", sk)
	}
	if _, err := Find("missing", root); err == nil {
		t.Fatal("missing skill must error")
	}
}

func TestDiscoverMetadataDoesNotNeedBody(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "big")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("x", 100000)
	write := "---\nname: big\ndescription: big skill\n---\n" + body
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(write), 0o644); err != nil {
		t.Fatal(err)
	}
	meta, err := DiscoverMetadata(filepath.Join(dir, "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if meta.Name != "big" || meta.Description != "big skill" {
		t.Fatalf("meta=%+v", meta)
	}
}

func TestFindRejectsInvalidNames(t *testing.T) {
	root := t.TempDir()
	for _, bad := range []string{"../escape", "a/b", "Upper", "", "a..b"} {
		if _, err := Find(bad, root); err == nil {
			t.Fatalf("skill name %q must be rejected", bad)
		}
	}
}
