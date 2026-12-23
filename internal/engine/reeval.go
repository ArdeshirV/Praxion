package engine

import (
	"fmt"
	"strings"

	"praxion/internal/core"
	"praxion/internal/inspection"
)

// ReevalResult summarizes a historical inspection-finding re-evaluation.
type ReevalResult struct {
	Checked      int      `json:"checked"`
	Superseded   []string `json:"superseded"`
	Genuine      []string `json:"genuine"`
	Inconclusive []string `json:"inconclusive"`
	Skipped      int      `json:"skipped"`
}

// ReevaluateInspectionFindings re-checks historical marker findings of a
// project against the current workspace with the corrected lexical scanner.
// Historical records are preserved: only a demonstrated false positive is
// transitioned to SUPERSEDED with an explicit reason and evidence reference;
// genuine findings stay active; unreproducible locations stay untouched.
// Re-running is idempotent (already SUPERSEDED/closed problems are skipped).
func (e Engine) ReevaluateInspectionFindings(projectID string) (ReevalResult, error) {
	var res ReevalResult
	st, _, err := e.Store.Load()
	if err != nil {
		return res, err
	}
	p, ok := st.Projects[projectID]
	if !ok {
		return res, fmt.Errorf("project %s not found", projectID)
	}
	if strings.TrimSpace(p.Workspace) == "" {
		return res, fmt.Errorf("project %s has no workspace directory configured", projectID)
	}
	for _, pr := range st.Problems {
		if pr.ProjectID != projectID || pr.Origin != "inspection" {
			continue
		}
		if pr.Status != core.ProblemDiscovered && pr.Status != core.ProblemAssessed &&
			pr.Status != core.ProblemReady && pr.Status != core.ProblemInProgress &&
			pr.Status != core.ProblemBlocked {
			res.Skipped++
			continue
		}
		kind, file, line, isMarker := inspection.MarkerLocation(pr.Title)
		if !isMarker {
			res.Skipped++
			continue
		}
		res.Checked++
		var present, falsePositive bool
		var reason string
		if !inspection.IsMarkerSource(file) {
			// The finding was produced by the earlier scanner that also scanned
			// documentation/test/config files; those are outside the current
			// marker scope and can no longer be findings from inspection.
			present, falsePositive = false, true
			reason = "file is outside the current marker scan scope (documentation, tests and config are no longer scanned)"
		} else {
			present, falsePositive, reason = inspection.RecheckMarker(p.Workspace, kind, file, line)
		}
		switch {
		case present:
			res.Genuine = append(res.Genuine, pr.ID)
		case falsePositive:
			evidence := fmt.Sprintf("inspection-reeval:%s:%d:%s", file, line, kind)
			resolution := "SUPERSEDED: " + inspection.DescribeDecision(present, falsePositive, reason) +
				"; original finding preserved in history"
			if _, terr := e.Store.TransitionProblemStatus(pr.ID, core.ProblemSuperseded, resolution, []string{evidence}); terr != nil {
				return res, fmt.Errorf("supersede %s: %w", pr.ID, terr)
			}
			_ = e.Store.UpdateProblem(pr.ID, "ProblemReevaluated", func(q *core.Problem) error {
				if q.RootCause == "" {
					if inspection.IsMarkerSource(file) {
						q.RootCause = "former lexical marker scanner treated comment delimiters inside quoted strings as comments"
					} else {
						q.RootCause = "former workspace scanner included files outside the current product-source marker scope"
					}
				}
				return nil
			})
			res.Superseded = append(res.Superseded, pr.ID)
		default:
			res.Inconclusive = append(res.Inconclusive, pr.ID)
		}
	}
	return res, nil
}
