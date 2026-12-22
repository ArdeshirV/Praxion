package mcp

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"praxion/internal/core"
	"praxion/internal/engine"
)

func newMCPServer(t *testing.T) *Server {
	t.Helper()
	root := t.TempDir()
	store := core.Store{Path: filepath.Join(root, "praxion.db")}
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	err := store.Update("ProjectCreated", func(st *core.State) error {
		st.Projects["prj_1"] = core.Project{ID: "prj_1", Name: "mcp-demo", Development: "ACTIVE"}
		st.Tasks["task_1"] = core.Task{
			ID: "task_1", ProjectID: "prj_1", State: "READY", Command: []string{"true"},
			Workspace: "/tmp/ws1",
		}
		st.Subprojects["sub_1"] = core.Subproject{ID: "sub_1", ProjectID: "prj_1", Name: "core", Contract: "api", Acceptance: "works"}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return &Server{Store: store, Cfg: engine.DefaultConfig()}
}

func roundtrip(t *testing.T, s *Server, requests ...string) []map[string]any {
	t.Helper()
	in := strings.Join(requests, "\n") + "\n"
	var out bytes.Buffer
	if err := s.Serve(strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	var responses []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("invalid response line %q: %v", line, err)
		}
		responses = append(responses, m)
	}
	return responses
}

func TestInitializeAndToolsList(t *testing.T) {
	s := newMCPServer(t)
	responses := roundtrip(t, s,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","clientInfo":{"name":"test","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	)
	if len(responses) != 2 {
		t.Fatalf("notification must not get a response, got %d responses", len(responses))
	}
	init := responses[0]["result"].(map[string]any)
	if init["protocolVersion"] != "2024-11-05" {
		t.Fatalf("protocolVersion=%v", init["protocolVersion"])
	}
	info := init["serverInfo"].(map[string]any)
	if info["name"] != "praxion" {
		t.Fatalf("serverInfo=%v", info)
	}
	tools := responses[1]["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 9 {
		t.Fatalf("expected 9 read-only tools, got %d", len(tools))
	}
	for _, tl := range tools {
		name := tl.(map[string]any)["name"].(string)
		if strings.Contains(name, "create") || strings.Contains(name, "delete") || strings.Contains(name, "approve") {
			t.Fatalf("mutating tool exposed: %s", name)
		}
	}
}

func TestCallReadOnlyTools(t *testing.T) {
	s := newMCPServer(t)
	responses := roundtrip(t, s,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"praxion_project_list","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"praxion_plan","arguments":{"project":"mcp-demo"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"praxion_project_status","arguments":{"project":"missing"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"praxion_no_such_tool","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"bogus/method"}`,
	)
	// project list content is text JSON
	c1 := responses[0]["result"].(map[string]any)
	text := c1["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "mcp-demo") {
		t.Fatalf("project list text=%q", text)
	}
	// plan content has the executable task
	plan := responses[1]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(plan, "task_1") {
		t.Fatalf("plan text=%q", plan)
	}
	// unknown project -> isError tool result
	if responses[2]["result"].(map[string]any)["isError"] != true {
		t.Fatalf("missing project should be a tool error: %v", responses[2])
	}
	// unknown tool -> isError
	if responses[3]["result"].(map[string]any)["isError"] != true {
		t.Fatalf("unknown tool should be a tool error: %v", responses[3])
	}
	// unknown method -> JSON-RPC error -32601
	errObj := responses[4]["error"].(map[string]any)
	if int(errObj["code"].(float64)) != -32601 {
		t.Fatalf("error=%v", errObj)
	}
}

func TestParseError(t *testing.T) {
	s := newMCPServer(t)
	var out bytes.Buffer
	_ = s.Serve(strings.NewReader("not json\n"), &out)
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if int(m["error"].(map[string]any)["code"].(float64)) != -32700 {
		t.Fatalf("parse error expected: %v", m)
	}
}

func TestTaskAndEvidenceListSorted(t *testing.T) {
	srv := newMCPServer(t)
	for _, id := range []string{"t3", "t1", "t2"} {
		if err := srv.Store.Update("TaskCreated", func(st *core.State) error {
			st.Tasks[id] = core.Task{ID: id, ProjectID: "prj_1", State: "READY"}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		out, err := srv.run("praxion_task_list", "prj_1", 0)
		if err != nil {
			t.Fatal(err)
		}
		var arr []core.Task
		if err := json.Unmarshal([]byte(out), &arr); err != nil {
			t.Fatal(err)
		}
		for i := 1; i < len(arr); i++ {
			if arr[i-1].ID > arr[i].ID {
				t.Fatalf("tasks not sorted: %v", arr)
			}
		}
	}
}
