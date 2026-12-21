package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

func Digest(t Task) string {
	t.State = ""
	t.Reason = ""
	t.Worker = ""
	t.ApprovedDigest = ""
	b, _ := json.Marshal(t)
	return checksum(b)
}
func Validate(st State) error {
	colors := map[string]int{}
	var visit func(string) error
	visit = func(id string) error {
		if colors[id] == 1 {
			return fmt.Errorf("dependency cycle at %s", id)
		}
		if colors[id] == 2 {
			return nil
		}
		t, ok := st.Tasks[id]
		if !ok {
			return fmt.Errorf("unknown task %s", id)
		}
		colors[id] = 1
		for _, dep := range t.Dependencies {
			d, ok := st.Tasks[dep]
			if !ok || d.ProjectID != t.ProjectID {
				return fmt.Errorf("invalid dependency %s", dep)
			}
			if err := visit(dep); err != nil {
				return err
			}
		}
		colors[id] = 2
		return nil
	}
	for id, t := range st.Tasks {
		if _, ok := st.Projects[t.ProjectID]; !ok {
			return errors.New("task project missing")
		}
		if t.SubprojectID != "" {
			sub, ok := st.Subprojects[t.SubprojectID]
			if !ok || sub.ProjectID != t.ProjectID {
				return errors.New("invalid subproject")
			}
		}
		if err := visit(id); err != nil {
			return err
		}
	}
	return nil
}
func Transition(t *Task, to string) error {
	allowed := map[string]string{
		"DRAFT":                "READY CANCELLED",
		"READY":                "ASSIGNED BLOCKED WAITING CANCELLED",
		"ASSIGNED":             "RUNNING BLOCKED WAITING CANCELLED",
		"RUNNING":              "REVIEW_REQUIRED FAILED BLOCKED WAITING CANCELLED",
		"WAITING":              "READY BLOCKED CANCELLED",
		"BLOCKED":              "READY CANCELLED",
		"FAILED":               "READY CANCELLED",
		"REVIEW_REQUIRED":      "INTEGRATION_REQUIRED FAILED BLOCKED",
		"INTEGRATION_REQUIRED": "COMPLETED FAILED BLOCKED WAITING",
	}
	for _, v := range strings.Fields(allowed[t.State]) {
		if v == to {
			t.State = to
			return nil
		}
	}
	return fmt.Errorf("invalid transition %s to %s", t.State, to)
}
func Ready(st State, t Task) string {
	if t.State != "READY" {
		return t.State + ": " + t.Reason
	}
	if st.Projects[t.ProjectID].Development != "ACTIVE" {
		return "lifecycle not ACTIVE"
	}
	switch EffectiveMode(st.Projects[t.ProjectID]) {
	case "OBSERVE", "PLAN", "REVIEW", "RECOVERY":
		return "project mode " + EffectiveMode(st.Projects[t.ProjectID]) + " does not permit execution"
	}
	if len(t.Command) == 0 {
		switch t.Mode {
		case "model":
			if t.Prompt == "" || t.Model == "" {
				return "model task missing prompt/model"
			}
		case "autofix":
			if t.Prompt == "" || t.Model == "" {
				return "autofix task missing prompt/model"
			}
			if t.Workspace == "" {
				return "autofix task missing workspace"
			}
		default:
			return "no command (or model task missing prompt/model)"
		}
	}
	if EffectiveMode(st.Projects[t.ProjectID]) == "ASSISTED_EXECUTION" {
		if t.Risk != "R0" && t.ApprovedDigest != Digest(t) {
			return "human approval required (ASSISTED_EXECUTION)"
		}
	} else if (t.Risk == "R2" || t.Risk == "R3") && t.ApprovedDigest != Digest(t) {
		return "human approval required for exact task package"
	}
	for _, dep := range t.Dependencies {
		if st.Tasks[dep].State != "COMPLETED" {
			return "dependency incomplete: " + dep
		}
	}
	// Subproject-level dependencies gate every task in the dependent
	// subproject: all tasks of the required subproject must complete first.
	if t.SubprojectID != "" {
		if sp, ok := st.Subprojects[t.SubprojectID]; ok {
			for _, depSub := range sp.Dependencies {
				for _, other := range st.Tasks {
					if other.ProjectID == t.ProjectID && other.SubprojectID == depSub &&
						other.State != "COMPLETED" && other.State != "CANCELLED" {
						return "dependency subproject incomplete: " + depSub + " (" + other.ID + " " + other.State + ")"
					}
				}
			}
		}
	}
	return ""
}
func Conflicts(a, b Task) bool {
	x, _ := filepath.Abs(a.Workspace)
	y, _ := filepath.Abs(b.Workspace)
	if x == y || strings.HasPrefix(x, y+string(filepath.Separator)) || strings.HasPrefix(y, x+string(filepath.Separator)) {
		return true
	}
	for _, r := range a.Resources {
		for _, s := range b.Resources {
			if r == s {
				return true
			}
		}
	}
	return false
}

// OperatingModes are the defined project operating modes (spec section 22).
// Modes constrain execution; they never weaken UREP, evidence, or risk
// authorization policies.
var OperatingModes = []string{
	"OBSERVE",              // read-only inspection and assessment
	"PLAN",                 // research, architecture, planning without implementation
	"ASSISTED_EXECUTION",   // execute with approval checkpoints on R1..R3
	"AUTONOMOUS_EXECUTION", // execute authorized work within limits; R2/R3 still need approval
	"RECOVERY",             // reconstruct and reconcile interrupted execution only
	"REVIEW",               // independently validate existing work, no execution
	"MAINTENANCE",          // reassess an accepted project; autonomous execution like AUTONOMOUS_EXECUTION
}

// EffectiveMode returns the project's mode, defaulting to AUTONOMOUS_EXECUTION
// for records created before modes existed.
func EffectiveMode(p Project) string {
	for _, m := range OperatingModes {
		if p.Mode == m {
			return m
		}
	}
	return "AUTONOMOUS_EXECUTION"
}

// ValidMode reports whether m is a defined operating mode.
func ValidMode(m string) bool {
	for _, x := range OperatingModes {
		if x == m {
			return true
		}
	}
	return false
}
