package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// validateTaskWorkspace enforces workspace containment at the execution
// boundary. When the project configures an explicit workspace directory, the
// task workspace must resolve (after symlink canonicalization) inside it;
// otherwise the task's own authorized directory is used. Paths that are empty,
// the filesystem root, or escape through symlinks are rejected.
func validateTaskWorkspace(root, projectWorkspace, taskWorkspace string) error {
	if strings.TrimSpace(taskWorkspace) == "" {
		return errors.New("task workspace is not configured")
	}
	tw := taskWorkspace
	if !filepath.IsAbs(tw) {
		tw = filepath.Join(root, tw)
	}
	tw = filepath.Clean(tw)
	if tw == string(filepath.Separator) || tw == filepath.VolumeName(tw)+string(filepath.Separator) {
		return fmt.Errorf("refusing to execute in filesystem root %q", tw)
	}
	if strings.TrimSpace(projectWorkspace) == "" {
		return nil
	}
	pw := projectWorkspace
	if !filepath.IsAbs(pw) {
		pw = filepath.Join(root, pw)
	}
	pwAbs, err := canonicalPath(pw)
	if err != nil {
		return fmt.Errorf("project workspace %q is not usable: %w", projectWorkspace, err)
	}
	twAbs, err := canonicalPath(tw)
	if err != nil {
		return fmt.Errorf("task workspace %q is not usable: %w", taskWorkspace, err)
	}
	rel, err := filepath.Rel(pwAbs, twAbs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("task workspace %q escapes authorized project workspace %q", taskWorkspace, projectWorkspace)
	}
	return nil
}

// canonicalPath resolves symlinks for an existing path, or for the deepest
// existing ancestor plus the remaining suffix when the directory is not yet
// created (so a symlinked parent cannot be used to escape later).
func canonicalPath(p string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved, nil
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	cur := abs
	var suffix []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs), nil
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

var _ = os.Stat
