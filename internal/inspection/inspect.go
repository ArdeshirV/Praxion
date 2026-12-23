// Package inspection performs bounded, deterministic inspection of a project
// workspace: it discovers files, build systems, tests and TODO/FIXME markers
// and produces evidence-backed findings. It never reads known secret files and
// never scans dependency caches or generated directories.
package inspection

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Finding is a deterministic, evidence-backed observation about a workspace.
type Finding struct {
	Category    string `json:"category"` // defect, technical_debt, documentation, testing, improvement
	Title       string `json:"title"`
	Description string `json:"description"`
	Component   string `json:"component,omitempty"`
	Severity    string `json:"severity"` // LOW, MEDIUM, HIGH, CRITICAL
	Evidence    string `json:"evidence"` // file or file:line reference
}

// Report is the structured result of a bounded workspace inspection.
type Report struct {
	Root                 string         `json:"root"`
	FileCount            int            `json:"file_count"`
	Scanned              int            `json:"scanned"`
	Truncated            bool           `json:"truncated"`
	Languages            map[string]int `json:"languages"`
	BuildFiles           []string       `json:"build_files,omitempty"`
	TestFiles            []string       `json:"test_files,omitempty"`
	Markers              []Marker       `json:"markers,omitempty"`
	Findings             []Finding      `json:"findings"`
	VerificationCommands []string       `json:"verification_commands,omitempty"`
}

// Marker is a TODO/FIXME/HACK/XXX marker found in source.
type Marker struct {
	Kind string `json:"kind"`
	File string `json:"file"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

// Limits bound inspection cost.
type Limits struct {
	MaxFiles    int
	MaxFileSize int64
	MaxMarkers  int
}

func DefaultLimits() Limits {
	return Limits{MaxFiles: 4000, MaxFileSize: 512 * 1024, MaxMarkers: 200}
}

var skipDirs = map[string]bool{
	".git": true, ".hg": true, ".svn": true, "node_modules": true, "vendor": true,
	".praxion": true, ".circular": true, "build": true, "dist": true, "bin": true,
	"target": true, ".cache": true, "__pycache__": true, ".idea": true, ".vscode": true,
}

var skipExt = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".pdf": true, ".zip": true,
	".gz": true, ".bz2": true, ".xz": true, ".exe": true, ".dll": true, ".so": true,
	".dylib": true, ".o": true, ".a": true, ".class": true, ".jar": true, ".db": true,
	".sqlite": true, ".bin": true, ".wasm": true, ".ico": true, ".woff": true, ".woff2": true,
}

var secretNames = map[string]bool{
	".env": true, "secrets.json": true, "credentials": true, "id_rsa": true, "id_ed25519": true,
	".netrc": true, ".npmrc": true, ".pypirc": true,
}

var langExt = map[string]string{
	".go": "go", ".py": "python", ".js": "javascript", ".ts": "typescript", ".jsx": "javascript",
	".tsx": "typescript", ".cpp": "cpp", ".cc": "cpp", ".cxx": "cpp", ".c": "c", ".h": "c/cpp",
	".hpp": "cpp", ".rs": "rust", ".java": "java", ".rb": "ruby", ".php": "php", ".cs": "csharp",
	".sh": "shell", ".ps1": "powershell", ".sql": "sql", ".md": "markdown", ".json": "json",
	".yaml": "yaml", ".yml": "yaml", ".toml": "toml", ".xml": "xml", ".html": "html", ".css": "css",
	".kt": "kotlin", ".swift": "swift", ".lua": "lua", ".m": "objective-c",
}

var buildFiles = map[string]bool{
	"go.mod": true, "go.sum": true, "Makefile": true, "makefile": true, "CMakeLists.txt": true,
	"package.json": true, "Cargo.toml": true, "pyproject.toml": true, "setup.py": true,
	"requirements.txt": true, "pom.xml": true, "build.gradle": true, "build.gradle.kts": true,
	"Dockerfile": true, "compose.yaml": true, "docker-compose.yml": true,
}

var markerKinds = []string{"TODO", "FIXME", "HACK", "XXX", "BUG"}

// Inspect walks root with bounded effort and returns deterministic findings.
func Inspect(root string, lim Limits) (Report, error) {
	if lim.MaxFiles <= 0 {
		lim.MaxFiles = DefaultLimits().MaxFiles
	}
	if lim.MaxFileSize <= 0 {
		lim.MaxFileSize = DefaultLimits().MaxFileSize
	}
	if lim.MaxMarkers <= 0 {
		lim.MaxMarkers = DefaultLimits().MaxMarkers
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return Report{}, err
	}
	fi, err := os.Stat(abs)
	if err != nil || !fi.IsDir() {
		return Report{}, fmt.Errorf("workspace %s is not a directory", root)
	}
	rep := Report{Root: abs, Languages: map[string]int{}}
	hasGoTests := false
	err = filepath.WalkDir(abs, func(path string, d os.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		rel, _ := filepath.Rel(abs, path)
		if d.IsDir() {
			if rel != "." && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			rep.FileCount++
		}
		if rep.Scanned >= lim.MaxFiles {
			rep.Truncated = true
			return filepath.SkipAll
		}
		name := d.Name()
		if secretNames[name] || strings.HasPrefix(name, ".env.") && name != ".env.example" {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(name))
		if skipExt[ext] {
			return nil
		}
		if lang, ok := langExt[ext]; ok {
			rep.Languages[lang]++
		}
		if buildFiles[name] {
			rep.BuildFiles = append(rep.BuildFiles, rel)
		}
		if strings.HasSuffix(name, "_test.go") || strings.Contains(name, ".test.") || strings.Contains(name, "_test.") || name == "test_"+name {
			rep.TestFiles = append(rep.TestFiles, rel)
			if strings.HasSuffix(name, "_test.go") {
				hasGoTests = true
			}
		}
		info, ierr := d.Info()
		if ierr != nil || info.Size() > lim.MaxFileSize {
			return nil
		}
		if !isTextExt(ext, name) {
			return nil
		}
		rep.Scanned++
		if rep.Scanned > lim.MaxFiles*2 {
			rep.Truncated = true
			return filepath.SkipAll
		}
		// Marker scanning targets product source code. Documentation and test
		// fixtures mention marker words in prose/strings; scanning them floods
		// the persistent problem inventory with non-defect findings.
		if isSourceForMarkers(ext, name) {
			scanMarkers(&rep, abs, rel, path, lim)
		}
		return nil
	})
	if err != nil {
		return Report{}, err
	}
	sort.Strings(rep.BuildFiles)
	sort.Strings(rep.TestFiles)
	if hasGoTests {
		rep.VerificationCommands = append(rep.VerificationCommands, "go test ./...")
	}
	if contains(rep.BuildFiles, "go.mod") && !hasGoTests {
		rep.VerificationCommands = append(rep.VerificationCommands, "go build ./...")
	}
	if contains(rep.BuildFiles, "Makefile") {
		rep.VerificationCommands = append(rep.VerificationCommands, "make test")
	}
	rep.Findings = deriveFindings(&rep)
	return rep, nil
}

// IsMarkerSource reports whether a relative path is within the current marker
// scanning scope (product source files; documentation, tests and config are
// excluded since the corrected scanner). It is used to re-evaluate findings
// produced by the earlier, broader scanner.
func IsMarkerSource(rel string) bool {
	base := filepath.Base(filepath.FromSlash(rel))
	ext := strings.ToLower(filepath.Ext(base))
	return isSourceForMarkers(ext, base)
}

// isSourceForMarkers reports whether a file is executable source suitable for
// TODO/FIXME marker scanning (documentation and tests are excluded).
func isSourceForMarkers(ext, name string) bool {
	lang, ok := langExt[ext]
	if !ok {
		return false
	}
	switch lang {
	case "markdown", "json", "yaml", "toml", "xml", "html", "css":
		return false
	}
	low := strings.ToLower(name)
	if strings.HasSuffix(low, "_test.go") || strings.HasSuffix(low, ".test.go") ||
		strings.HasSuffix(low, "_test.py") || strings.HasPrefix(low, "test_") {
		return false
	}
	for _, seg := range strings.Split(strings.ToLower(filepath.ToSlash(name)), "/") {
		if seg == "testdata" || seg == "tests" || seg == "__tests__" {
			return false
		}
	}
	return true
}

func isTextExt(ext, name string) bool {
	if ext == "" {
		switch name {
		case "Makefile", "Dockerfile", "LICENSE", "README", "go.mod", "go.sum":
			return true
		}
		return false
	}
	if lang, ok := langExt[ext]; ok {
		return lang != "json" || strings.Contains(name, "config") || strings.Contains(name, "package") || strings.Contains(name, "tsconfig")
	}
	switch ext {
	case ".txt", ".cfg", ".ini", ".conf", ".env.example", ".gitignore", ".editorconfig":
		return true
	}
	return false
}

func scanMarkers(rep *Report, abs, rel, path string, lim Limits) {
	if _, err := os.Stat(abs); err != nil {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 256*1024)
	line := 0
	// Lexical state carried across lines: markers inside multi-line raw strings
	// (backtick-delimited) or block comments are not reported. This is lexical
	// scanning, not a language parser: uncertain constructs are treated
	// conservatively (only comment-delimited markers outside strings count).
	inRaw, inBlock := false, false
	for sc.Scan() {
		line++
		text := sc.Text()
		if len(text) > 2000 {
			text = text[:2000]
		}
		startRaw, startBlock := inRaw, inBlock
		_, inRaw, inBlock = advanceLexicalState(text, inRaw, inBlock)
		// A line wholly inside a raw string has no comment markers.
		// Lines with an inline comment outside strings are handled below.
		for _, kind := range markerKinds {
			idx := strings.Index(text, kind)
			if idx < 0 {
				continue
			}
			// require marker as a word boundary to avoid matching identifiers
			before := byte(' ')
			if idx > 0 {
				before = text[idx-1]
			}
			after := byte(' ')
			if idx+len(kind) < len(text) {
				after = text[idx+len(kind)]
			}
			if isWordByte(before) || isWordByte(after) {
				continue
			}
			// A marker is a TODO-style comment, not a word inside code/strings
			// (e.g. the scanner's own marker list or prose in string literals).
			if !markerIsInComment(text, idx, startRaw, startBlock) {
				continue
			}
			if len(rep.Markers) >= lim.MaxMarkers {
				return
			}
			rep.Markers = append(rep.Markers, Marker{Kind: kind, File: rel, Line: line, Text: strings.TrimSpace(text)})
		}
	}
}

// markerInComment reports whether the marker at idx lies after a comment
// delimiter on the same line (//, /*, or # for hash-comment languages).
func markerInComment(text string, idx int) bool {
	// Walk the prefix tracking string literals so a comment delimiter inside
	// a quoted string (e.g. "http://...", "#tag", or the scanner's own list
	// of marker words) is not mistaken for a real comment. The marker must
	// also be the first word of the comment (after optional spaces or
	// punctuation like ":", "-", "*"), so prose such as "a TODO/FIXME marker"
	// in an explanatory comment is not reported.
	inQuote := byte(0)
	commentStart := -1
	for i := 0; i < idx; i++ {
		c := text[i]
		if inQuote != 0 {
			if c == '\\' && i+1 < idx {
				i++ // skip escaped character
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		switch c {
		case '"', '\'', '`':
			inQuote = c
		case '/':
			if i+1 < idx && text[i+1] == '/' {
				commentStart = i + 2
				i = idx // line comment starts here; no need to scan further
			} else if i+1 < idx && text[i+1] == '*' {
				commentStart = i + 2
			}
		case '#':
			if i == 0 || text[i-1] == ' ' || text[i-1] == '\t' {
				commentStart = i + 1
			}
		}
		if commentStart >= 0 && i >= idx-1 {
			break
		}
	}
	if commentStart < 0 {
		return false
	}
	// Everything between the comment delimiter and the marker must be
	// whitespace or simple punctuation (start-of-comment marker).
	for _, r := range text[commentStart:idx] {
		if r == ' ' || r == '\t' || r == ':' || r == '-' || r == '*' || r == '(' || r == '[' || r == '#' {
			continue
		}
		return false
	}
	return true
}

// advanceLexicalState updates cross-line block-comment and backtick raw-string
// state for one line. Returns whether a comment was active at line start
// (unused by caller order) plus end states. A marker is reported only when it
// is at line depth inside a comment; markers inside raw strings are skipped by
// checking against the state computed up to the marker.
func advanceLexicalState(line string, inRaw, inBlock bool) (startedInComment bool, rawEnd, blockEnd bool) {
	raw, block := inRaw, inBlock
	startedInComment = inBlock
	for i := 0; i < len(line); i++ {
		c := line[i]
		if raw {
			if c == '\\' && i+1 < len(line) {
				i++
				continue
			}
			if c == '`' {
				raw = false
			}
			continue
		}
		if block {
			if c == '*' && i+1 < len(line) && line[i+1] == '/' {
				block = false
				i++
			}
			continue
		}
		if c == '`' {
			raw = true
			continue
		}
		if c == '/' && i+1 < len(line) {
			if line[i+1] == '/' {
				break // rest of line is line comment
			}
			if line[i+1] == '*' {
				block = true
				i++
				continue
			}
		}
	}
	return startedInComment, raw, block
}

// markerIsInComment reports whether a marker at idx is inside comment text,
// honoring cross-line raw-string and block-comment state. Lexical scanning
// only: quoted strings on the same line and backtick raw strings (including
// multi-line) are excluded; unsupported literal forms are treated
// conservatively (no finding).
func markerIsInComment(text string, idx int, inRaw, inBlock bool) bool {
	if inBlock {
		return true
	}
	if inRaw {
		// The marker counts only if a closing backtick appears before it and
		// a comment delimiter follows on the remainder.
		raw, _ := bool2(inRaw), false
		_ = raw
		prefix := text[:idx]
		closeIdx := strings.IndexByte(prefix, '`')
		if closeIdx < 0 {
			return false
		}
		return markerInComment(prefix[closeIdx+1:]+text[idx:], idx-closeIdx-1)
	}
	return markerInComment(text, idx)
}

func bool2(b bool) bool { return b }

func isWordByte(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func deriveFindings(rep *Report) []Finding {
	var out []Finding
	for _, m := range rep.Markers {
		sev := "LOW"
		cat := "technical_debt"
		title := fmt.Sprintf("%s marker in %s:%d", m.Kind, m.File, m.Line)
		switch m.Kind {
		case "FIXME", "BUG":
			sev = "MEDIUM"
			cat = "defect"
		case "HACK":
			cat = "technical_debt"
		}
		out = append(out, Finding{
			Category:    cat,
			Title:       title,
			Description: m.Text,
			Component:   m.File,
			Severity:    sev,
			Evidence:    fmt.Sprintf("%s:%d", m.File, m.Line),
		})
	}
	if contains(rep.BuildFiles, "go.mod") && len(rep.TestFiles) == 0 {
		out = append(out, Finding{
			Category:    "testing",
			Title:       "Go project has no tests",
			Description: "go.mod present but no *_test.go files were found; verification cannot be independent.",
			Component:   "go.mod",
			Severity:    "MEDIUM",
			Evidence:    "go.mod",
		})
	}
	if len(rep.TestFiles) == 0 && len(rep.BuildFiles) > 0 {
		out = append(out, Finding{
			Category:    "testing",
			Title:       "No test files found",
			Description: "Build files were found but no test files were detected in the workspace.",
			Severity:    "LOW",
			Evidence:    strings.Join(rep.BuildFiles, ","),
		})
	}
	if len(rep.Languages) > 0 && len(rep.BuildFiles) == 0 {
		out = append(out, Finding{
			Category:    "documentation",
			Title:       "No recognized build system",
			Description: "Source files were found but no go.mod/Makefile/package.json/Cargo.toml/CMakeLists.txt was detected.",
			Severity:    "LOW",
			Evidence:    "workspace root",
		})
	}
	return out
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// Observations renders the report as concise, evidence-tagged text suitable
// for model context or problem persistence. Secrets are never included.
func (r Report) Observations() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Workspace: %s (files=%d scanned=%d truncated=%v)\n", r.Root, r.FileCount, r.Scanned, r.Truncated)
	if len(r.Languages) > 0 {
		keys := make([]string, 0, len(r.Languages))
		for k := range r.Languages {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%d", k, r.Languages[k]))
		}
		sb.WriteString("Languages: " + strings.Join(parts, ", ") + "\n")
	}
	if len(r.BuildFiles) > 0 {
		sb.WriteString("Build files: " + strings.Join(r.BuildFiles, ", ") + "\n")
	}
	if len(r.TestFiles) > 0 {
		sb.WriteString("Test files: " + strings.Join(r.TestFiles, ", ") + "\n")
	}
	if len(r.VerificationCommands) > 0 {
		sb.WriteString("Suggested verification: " + strings.Join(r.VerificationCommands, "; ") + "\n")
	}
	for _, m := range r.Markers {
		fmt.Fprintf(&sb, "Marker %s at %s:%d: %s\n", m.Kind, m.File, m.Line, m.Text)
	}
	for _, f := range r.Findings {
		fmt.Fprintf(&sb, "Finding [%s/%s] %s — %s (evidence: %s)\n", f.Severity, f.Category, f.Title, f.Description, f.Evidence)
	}
	return sb.String()
}

// ContextFiles returns up to maxFiles non-secret text source files from root
// with their contents, subject to maxBytes total. Source languages are
// preferred over docs/config. Used to give a model bounded, secret-free view
// of a workspace.
func ContextFiles(root string, maxFiles int, maxBytes int) (map[string]string, bool) {
	if maxFiles <= 0 {
		maxFiles = 6
	}
	if maxBytes <= 0 {
		maxBytes = 64 * 1024
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, true
	}
	type cand struct {
		rel  string
		size int64
		rank int
	}
	var cands []cand
	_ = filepath.WalkDir(abs, func(path string, d os.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		rel, _ := filepath.Rel(abs, path)
		if d.IsDir() {
			if rel != "." && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		name := d.Name()
		if secretNames[name] || (strings.HasPrefix(name, ".env.") && name != ".env.example") {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(name))
		if skipExt[ext] {
			return nil
		}
		lang, ok := langExt[ext]
		if !ok || (lang != "go" && lang != "c" && lang != "cpp" && lang != "python" && lang != "javascript" && lang != "typescript" && lang != "rust" && lang != "shell") {
			return nil
		}
		fi, ierr := d.Info()
		if ierr != nil || fi.Size() > 128*1024 {
			return nil
		}
		rank := 0
		if strings.Contains(name, "_test.") || strings.Contains(name, ".test.") {
			rank = 1 // include tests but after sources
		}
		cands = append(cands, cand{rel: rel, size: fi.Size(), rank: rank})
		return nil
	})
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].rank != cands[j].rank {
			return cands[i].rank < cands[j].rank
		}
		if cands[i].rel != cands[j].rel {
			return cands[i].rel < cands[j].rel
		}
		return false
	})
	out := map[string]string{}
	truncated := false
	total := 0
	for _, c := range cands {
		if len(out) >= maxFiles || total+int(c.size) > maxBytes {
			truncated = true
			break
		}
		b, rerr := os.ReadFile(filepath.Join(abs, c.rel))
		if rerr != nil {
			continue
		}
		out[c.rel] = string(b)
		total += len(b)
	}
	return out, truncated
}
