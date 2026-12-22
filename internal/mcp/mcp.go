// Package mcp implements Praxion as an MCP (Model Context Protocol) server
// over stdio, speaking newline-delimited JSON-RPC 2.0.
//
// Least privilege: the server exposes read-only inspection tools only
// (capabilities, projects, status, tasks, plan, decomposition analysis,
// evidence, journal tail). No mutating operation is exposed. Every tool
// reads through the same journaled store and governance as the CLI.
package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"sync"

	"praxion/internal/core"
	"praxion/internal/decomposition"
	"praxion/internal/engine"
)

const protocolVersion = "2024-11-05"

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Server handles MCP requests against a Praxion store.
type Server struct {
	Store core.Store
	Cfg   engine.Config
	mu    sync.Mutex // serialize writes to the output stream
}

// Serve reads newline-delimited JSON-RPC requests from r and writes responses
// to w until EOF. Notifications (no id) produce no response.
func (s *Server) Serve(r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(w)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			s.emit(enc, response{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "parse error"}})
			continue
		}
		if len(req.ID) == 0 {
			// notification (e.g. notifications/initialized): no response
			continue
		}
		resp := s.handle(req)
		s.emit(enc, resp)
	}
	return sc.Err()
}

func (s *Server) emit(enc *json.Encoder, resp response) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = enc.Encode(resp)
}

func (s *Server) handle(req request) response {
	resp := response{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		resp.Result = map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "praxion", "version": core.Version},
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": s.tools()}
	case "tools/call":
		result, err := s.callTool(req.Params)
		if err != nil {
			resp.Result = map[string]any{
				"content": []map[string]string{{"type": "text", "text": err.Error()}},
				"isError": true,
			}
		} else {
			resp.Result = result
		}
	default:
		resp.Error = &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)}
	}
	return resp
}

func (s *Server) tools() []tool {
	projectArg := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"project": map[string]any{"type": "string", "description": "project id or name"},
		},
		"required": []string{"project"},
	}
	empty := map[string]any{"type": "object", "properties": map[string]any{}}
	return []tool{
		{Name: "praxion_capabilities", Description: "Implemented capabilities and explicit non-implemented list", InputSchema: empty},
		{Name: "praxion_project_list", Description: "List projects with lifecycle and progress state", InputSchema: empty},
		{Name: "praxion_project_status", Description: "Task states, evidence outcomes and incomplete work for a project", InputSchema: projectArg},
		{Name: "praxion_task_list", Description: "List tasks of a project", InputSchema: projectArg},
		{Name: "praxion_plan", Description: "Deterministic execution plan: executable, waiting and blocked tasks with reasons", InputSchema: projectArg},
		{Name: "praxion_decompose", Description: "PDP structural analysis: independence classification, integration order, parallel groups, findings", InputSchema: projectArg},
		{Name: "praxion_evidence_list", Description: "Evidence records for a project", InputSchema: projectArg},
		{Name: "praxion_problem_list", Description: "Persistent problem/improvement records for a project with summary", InputSchema: projectArg},
		{Name: "praxion_journal", Description: "Recent journal events", InputSchema: map[string]any{
			"type": "object", "properties": map[string]any{
				"limit": map[string]any{"type": "integer", "description": "max events (default 20)"},
			},
		}},
	}
}

func (s *Server) callTool(raw json.RawMessage) (any, error) {
	var call struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(raw, &call); err != nil {
		return nil, fmt.Errorf("invalid tools/call params: %w", err)
	}
	var args struct {
		Project string `json:"project"`
		Limit   int    `json:"limit"`
	}
	if len(call.Arguments) > 0 {
		_ = json.Unmarshal(call.Arguments, &args)
	}
	text, err := s.run(call.Name, args.Project, args.Limit)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"content": []map[string]string{{"type": "text", "text": text}},
	}, nil
}

func (s *Server) run(name, projectRef string, limit int) (string, error) {
	load := func() (core.State, error) {
		st, _, err := s.Store.Load()
		return st, err
	}
	findProject := func(st core.State, ref string) (core.Project, error) {
		if ref == "" {
			return core.Project{}, fmt.Errorf("argument 'project' is required")
		}
		if p, ok := st.Projects[ref]; ok {
			return p, nil
		}
		for _, p := range st.Projects {
			if p.Name == ref {
				return p, nil
			}
		}
		return core.Project{}, fmt.Errorf("project %q not found", ref)
	}
	toJSON := func(v any) (string, error) {
		b, err := json.Marshal(v)
		return string(b), err
	}
	switch name {
	case "praxion_capabilities":
		return toJSON(map[string]any{
			"framework": "praxion", "version": core.Version,
			"mcp_server":    "stdio JSON-RPC 2.0 (read-only tools)",
			"exposed_tools": []string{"capabilities", "project_list", "project_status", "task_list", "plan", "decompose", "evidence_list", "problem_list", "journal"},
		})
	case "praxion_project_list":
		st, err := load()
		if err != nil {
			return "", err
		}
		out := make([]core.Project, 0, len(st.Projects))
		for _, p := range st.Projects {
			out = append(out, p)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		return toJSON(out)
	case "praxion_project_status":
		st, err := load()
		if err != nil {
			return "", err
		}
		p, err := findProject(st, projectRef)
		if err != nil {
			return "", err
		}
		counts := map[string]int{}
		incomplete := map[string]string{}
		for _, t := range st.Tasks {
			if t.ProjectID != p.ID {
				continue
			}
			counts[t.State]++
			if t.State != "COMPLETED" && t.State != "CANCELLED" {
				incomplete[t.ID] = t.State + ": " + t.Reason
			}
		}
		evidence := map[string]int{}
		for _, ev := range st.Evidence {
			if ev.ProjectID == p.ID {
				evidence[ev.Outcome]++
			}
		}
		ps, _ := s.Store.ProblemsSummary(p.ID)
		return toJSON(map[string]any{"project": p, "task_states": counts, "evidence_outcomes": evidence, "incomplete": incomplete, "problems": ps})
	case "praxion_task_list":
		st, err := load()
		if err != nil {
			return "", err
		}
		p, err := findProject(st, projectRef)
		if err != nil {
			return "", err
		}
		out := make([]core.Task, 0)
		for _, t := range st.Tasks {
			if t.ProjectID == p.ID {
				out = append(out, t)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		return toJSON(out)
	case "praxion_plan":
		st, err := load()
		if err != nil {
			return "", err
		}
		p, err := findProject(st, projectRef)
		if err != nil {
			return "", err
		}
		plan, err := (engine.Engine{Store: s.Store, Cfg: s.Cfg}).ComputePlan(st, p.ID)
		if err != nil {
			return "", err
		}
		return toJSON(plan)
	case "praxion_decompose":
		st, err := load()
		if err != nil {
			return "", err
		}
		p, err := findProject(st, projectRef)
		if err != nil {
			return "", err
		}
		report, err := decomposition.Analyze(st, p.ID)
		if err != nil {
			return "", err
		}
		return toJSON(report)
	case "praxion_evidence_list":
		st, err := load()
		if err != nil {
			return "", err
		}
		p, err := findProject(st, projectRef)
		if err != nil {
			return "", err
		}
		out := make([]core.Evidence, 0)
		for _, ev := range st.Evidence {
			if ev.ProjectID == p.ID {
				out = append(out, ev)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		return toJSON(out)
	case "praxion_problem_list":
		st, err := load()
		if err != nil {
			return "", err
		}
		p, err := findProject(st, projectRef)
		if err != nil {
			return "", err
		}
		items, err := s.Store.ListProblems(p.ID, "", "")
		if err != nil {
			return "", err
		}
		sum, err := s.Store.ProblemsSummary(p.ID)
		if err != nil {
			return "", err
		}
		return toJSON(map[string]any{"problems": items, "summary": sum})
	case "praxion_journal":
		if limit <= 0 {
			limit = 20
		}
		b, err := s.Store.Journal()
		if err != nil {
			return "", err
		}
		lines := splitLines(string(b))
		if len(lines) > limit {
			lines = lines[len(lines)-limit:]
		}
		return toJSON(lines)
	default:
		return "", fmt.Errorf("unknown tool: %s", name)
	}
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			if i > start {
				out = append(out, s[start:i])
			}
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}
