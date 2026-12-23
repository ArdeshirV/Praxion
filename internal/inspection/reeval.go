package inspection

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var markerTitleRe = regexp.MustCompile(`^(TODO|FIXME|HACK|XXX|BUG) marker in (.+):(\d+)$`)

// MarkerLocation extracts kind/file/line from a marker finding title.
func MarkerLocation(title string) (kind, file string, line int, ok bool) {
	m := markerTitleRe.FindStringSubmatch(strings.TrimSpace(title))
	if m == nil {
		return "", "", 0, false
	}
	n, err := strconv.Atoi(m[3])
	if err != nil || n < 1 {
		return "", "", 0, false
	}
	return m[1], m[2], n, true
}

// RecheckMarker evaluates a historical marker finding against the current
// file content with the corrected lexical scanner. It returns:
//   - present: the marker is still a valid comment finding;
//   - falsePositive: the location still contains the marker word but it is no
//     longer inside a comment/string-safe context (e.g. quoted literal);
//   - located: the file and line were read successfully.
//
// If the file or line no longer exists, present=false and falsePositive=false:
// absence of reproduction is NOT proof that the historical finding was a false
// positive.
func RecheckMarker(root, kind, file string, line int) (present, falsePositive bool, reason string) {
	abs := filepath.Join(root, filepath.FromSlash(file))
	f, err := os.Open(abs)
	if err != nil {
		return false, false, "source location unavailable (not treated as false positive)"
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 512*1024)
	cur := 0
	inRaw, inBlock := false, false
	for sc.Scan() {
		cur++
		text := sc.Text()
		if len(text) > 2000 {
			text = text[:2000]
		}
		startRaw, startBlock := inRaw, inBlock
		_, inRaw, inBlock = advanceLexicalState(text, inRaw, inBlock)
		if cur != line {
			continue
		}
		idx := strings.Index(text, kind)
		if idx < 0 {
			return false, false, "marker word no longer present at the recorded line"
		}
		valid := markerIsInComment(text, idx, startRaw, startBlock)
		if valid {
			return true, false, "marker still present as a comment"
		}
		return false, true, "marker word is inside a quoted/raw string literal or otherwise outside a comment (corrected lexical scanner)"
	}
	return false, false, "source location unavailable (not treated as false positive)"
}

// DescribeDecision renders a re-evaluation explanation for audit records.
func DescribeDecision(present, falsePositive bool, reason string) string {
	switch {
	case present:
		return "re-evaluated: genuine finding still present (" + reason + ")"
	case falsePositive:
		return "re-evaluated false positive: " + reason
	default:
		return "re-evaluated: inconclusive, preserved (" + reason + ")"
	}
}

var _ = fmt.Sprintf
