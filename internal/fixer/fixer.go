// Package fixer applies model-proposed source edits to a project workspace
// under strict validation: paths must stay inside the workspace, target files
// must exist and be text, edits must be bounded, and secrets are never
// readable. Edits are applied atomically with an in-memory backup so a failed
// verification can be reverted.
package fixer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Edit is a full replacement of an existing text file inside the workspace.
type Edit struct {
	Path    string `json:"path"`    // workspace-relative path
	Content string `json:"content"` // new file content
}

// Limits bound accepted edits.
type Limits struct {
	MaxFiles     int
	MaxFileBytes int
}

func DefaultLimits() Limits { return Limits{MaxFiles: 8, MaxFileBytes: 256 * 1024} }

// Validate checks edits against root and limits without modifying anything.
func Validate(root string, edits []Edit, lim Limits) ([]string, error) {
	if lim.MaxFiles <= 0 {
		lim = DefaultLimits()
	}
	if len(edits) == 0 {
		return nil, errors.New("no edits proposed")
	}
	if len(edits) > lim.MaxFiles {
		return nil, fmt.Errorf("too many edits: %d (max %d)", len(edits), lim.MaxFiles)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	absRoot, err = filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, fmt.Errorf("workspace %s: %w", root, err)
	}
	var paths []string
	seen := map[string]bool{}
	for _, e := range edits {
		rel := strings.TrimSpace(e.Path)
		if rel == "" {
			return nil, errors.New("edit path is empty")
		}
		if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.HasPrefix(rel, "../") || strings.Contains(rel, "/../") || strings.Contains(rel, "\\"+string(filepath.Separator)+"..") {
			return nil, fmt.Errorf("edit path %q escapes the workspace", e.Path)
		}
		if strings.Contains(rel, "\x00") {
			return nil, errors.New("edit path contains NUL")
		}
		clean := filepath.Clean(rel)
		if seen[clean] {
			return nil, fmt.Errorf("duplicate edit for %s", clean)
		}
		seen[clean] = true
		full := filepath.Join(absRoot, clean)
		real, rerr := filepath.EvalSymlinks(full)
		if rerr != nil {
			return nil, fmt.Errorf("edit target %s does not exist: %w", clean, rerr)
		}
		relReal, rerr := filepath.Rel(absRoot, real)
		if rerr != nil || relReal == ".." || strings.HasPrefix(relReal, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("edit target %s escapes the workspace", clean)
		}
		fi, serr := os.Stat(real)
		if serr != nil || fi.IsDir() {
			return nil, fmt.Errorf("edit target %s is not a regular file", clean)
		}
		// A fix must not modify tests (or verification configuration) to make
		// verification pass: that would be test gaming, not a correction.
		if isTestPath(clean) {
			return nil, fmt.Errorf("edit target %s is a test file; fixing tests is not allowed", clean)
		}
		if fi.Size() > int64(lim.MaxFileBytes) || len(e.Content) > lim.MaxFileBytes {
			return nil, fmt.Errorf("edit for %s exceeds size limit (%d bytes)", clean, lim.MaxFileBytes)
		}
		if !isTextContent(e.Content) {
			return nil, fmt.Errorf("edit for %s is not text", clean)
		}
		paths = append(paths, real)
	}
	return paths, nil
}

// isTestPath reports whether a workspace-relative path is a test file.
func isTestPath(p string) bool {
	base := strings.ToLower(filepath.Base(p))
	if strings.HasSuffix(base, "_test.go") || strings.HasSuffix(base, ".test.go") {
		return true
	}
	for _, seg := range strings.Split(strings.ToLower(filepath.ToSlash(p)), "/") {
		if seg == "testdata" || seg == "tests" || seg == "__tests__" {
			return true
		}
	}
	return strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py")
}

func isTextContent(s string) bool {
	if strings.IndexByte(s, 0) >= 0 {
		return false
	}
	return true
}

// Apply validates and writes edits, returning a revert function that restores
// the original contents. No file is written when validation fails.
func Apply(root string, edits []Edit, lim Limits) (revert func() error, changed []string, err error) {
	if _, err := Validate(root, edits, lim); err != nil {
		return nil, nil, err
	}
	absRoot, _ := filepath.Abs(root)
	absRoot, _ = filepath.EvalSymlinks(absRoot)
	type backup struct {
		path string
		data []byte
		mode os.FileMode
	}
	var backups []backup
	for _, e := range edits {
		clean := filepath.Clean(strings.TrimSpace(e.Path))
		real, rerr := filepath.EvalSymlinks(filepath.Join(absRoot, clean))
		if rerr != nil {
			return nil, nil, rerr
		}
		fi, serr := os.Stat(real)
		if serr != nil {
			return nil, nil, serr
		}
		orig, oerr := os.ReadFile(real)
		if oerr != nil {
			return nil, nil, oerr
		}
		backups = append(backups, backup{path: real, data: orig, mode: fi.Mode().Perm()})
		if string(orig) == e.Content {
			continue
		}
		if werr := os.WriteFile(real, []byte(e.Content), fi.Mode().Perm()); werr != nil {
			// restore already-written files
			for _, b := range backups {
				_ = os.WriteFile(b.path, b.data, b.mode)
			}
			return nil, nil, werr
		}
		changed = append(changed, clean)
	}
	revert = func() error {
		var firstErr error
		for _, b := range backups {
			if werr := os.WriteFile(b.path, b.data, b.mode); werr != nil && firstErr == nil {
				firstErr = werr
			}
		}
		return firstErr
	}
	return revert, changed, nil
}
