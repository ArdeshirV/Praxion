// Package skills implements Agent Skills-compatible discovery and validation.
//
// A Skill is a directory containing SKILL.md with YAML frontmatter (name,
// description, optional version) followed by instructions. Skills use
// progressive disclosure: discovery reads only metadata; the instruction body
// is loaded only when explicitly inspected or provisioned.
package skills

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var namePattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// ValidName enforces the lowercase-letters/digits/hyphens convention.
func ValidName(name string) bool { return namePattern.MatchString(name) }

// Metadata is the cheap, always-loaded part of a skill.
type Metadata struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Version     string `json:"version,omitempty"`
	Path        string `json:"path"` // directory containing SKILL.md
}

// Skill is the full record, including instructions (loaded on demand).
type Skill struct {
	Metadata
	Body       string   `json:"body,omitempty"`
	Scripts    []string `json:"scripts,omitempty"`
	References []string `json:"references,omitempty"`
}

// ParseFile reads one SKILL.md and returns metadata and body.
func ParseFile(path string) (Skill, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Skill{}, err
	}
	meta, body, err := Parse(string(raw))
	if err != nil {
		return Skill{}, fmt.Errorf("%s: %w", path, err)
	}
	meta.Path = filepath.Dir(path)
	if !ValidName(meta.Name) {
		return Skill{}, fmt.Errorf("%s: invalid skill name %q (lowercase letters, digits, hyphens)", path, meta.Name)
	}
	if strings.TrimSpace(meta.Description) == "" {
		return Skill{}, fmt.Errorf("%s: description is required", path)
	}
	sk := Skill{Metadata: meta, Body: body}
	sk.Scripts = listIfDir(filepath.Join(meta.Path, "scripts"))
	sk.References = listIfDir(filepath.Join(meta.Path, "references"))
	return sk, nil
}

// Parse extracts YAML frontmatter (--- ... ---) and the markdown body.
// It supports the scalar keys name, description, version — including quoted
// values and folded continuation lines ("  continued"). It is intentionally
// not a full YAML parser; unsupported constructs are rejected explicitly.
func Parse(content string) (Metadata, string, error) {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	if !strings.HasPrefix(content, "---\n") {
		return Metadata{}, "", errors.New("missing YAML frontmatter (must start with ---)")
	}
	rest := content[len("---\n"):]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return Metadata{}, "", errors.New("unterminated frontmatter (missing closing ---)")
	}
	front := rest[:end]
	body := rest[end+len("\n---"):]
	body = strings.TrimPrefix(body, "\n")
	var m Metadata
	lastKey := ""
	for _, line := range strings.Split(front, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			// continuation of previous scalar (folded text)
			if lastKey == "" {
				return Metadata{}, "", fmt.Errorf("unexpected indented line in frontmatter: %q", line)
			}
			cont := strings.TrimSpace(line)
			appendField(&m, lastKey, " "+cont)
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			return Metadata{}, "", fmt.Errorf("invalid frontmatter line: %q", line)
		}
		key = strings.TrimSpace(key)
		val = unquote(strings.TrimSpace(val))
		switch key {
		case "name", "description", "version":
			setField(&m, key, val)
			lastKey = key
		default:
			return Metadata{}, "", fmt.Errorf("unsupported frontmatter key %q", key)
		}
	}
	if m.Name == "" {
		return Metadata{}, "", errors.New("frontmatter missing name")
	}
	if m.Description == "" {
		return Metadata{}, "", errors.New("frontmatter missing description")
	}
	return m, body, nil
}

func unquote(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func setField(m *Metadata, key, val string) {
	switch key {
	case "name":
		m.Name = val
	case "description":
		m.Description = val
	case "version":
		m.Version = val
	}
}

func appendField(m *Metadata, key, val string) {
	switch key {
	case "description":
		m.Description += val
	case "version":
		m.Version += val
	}
}

// Discover scans root directories for <dir>/SKILL.md and nested one level
// deeper, returning metadata only (progressive disclosure: bodies are not
// read here beyond what parsing the file requires — ParseFile is used, but
// callers that only need metadata should use DiscoverMetadata).
func Discover(roots ...string) ([]Metadata, []error) {
	var out []Metadata
	var errs []error
	seen := map[string]bool{}
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			errs = append(errs, err)
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			file := filepath.Join(root, e.Name(), "SKILL.md")
			if _, err := os.Stat(file); err != nil {
				continue
			}
			meta, err := DiscoverMetadata(file)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if seen[meta.Name] {
				errs = append(errs, fmt.Errorf("duplicate skill name %q at %s", meta.Name, meta.Path))
				continue
			}
			seen[meta.Name] = true
			out = append(out, meta)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, errs
}

// DiscoverMetadata reads only the frontmatter block of a SKILL.md. Bodies are
// never loaded during discovery.
func DiscoverMetadata(path string) (Metadata, error) {
	f, err := os.Open(path)
	if err != nil {
		return Metadata{}, err
	}
	defer f.Close()
	buf := make([]byte, 8192)
	n, _ := f.Read(buf)
	head := string(buf[:n])
	if idx := strings.Index(head, "\n---"); idx >= 0 {
		head = head[:idx+4]
	}
	meta, _, err := Parse(head + "\n---\n")
	if err != nil {
		return Metadata{}, fmt.Errorf("%s: %w", path, err)
	}
	if !ValidName(meta.Name) {
		return Metadata{}, fmt.Errorf("%s: invalid skill name %q", path, meta.Name)
	}
	meta.Path = filepath.Dir(path)
	return meta, nil
}

// Find locates a skill by name across roots and loads its full content.
func Find(name string, roots ...string) (Skill, error) {
	if !ValidName(name) {
		return Skill{}, fmt.Errorf("invalid skill name %q (lowercase letters, digits, hyphens)", name)
	}
	for _, root := range roots {
		file := filepath.Join(root, name, "SKILL.md")
		if _, err := os.Stat(file); err == nil {
			return ParseFile(file)
		}
	}
	return Skill{}, fmt.Errorf("skill %q not found", name)
}

func listIfDir(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}
