package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateListenAddr(t *testing.T) {
	cases := []struct {
		addr  string
		token bool
		ok    bool
	}{
		{"127.0.0.1:7331", false, true},
		{"localhost:7331", false, true},
		{"[::1]:7331", false, true},
		{"0.0.0.0:7331", false, false},
		{":7331", false, false},
		{"192.168.1.10:7331", false, false},
		{"0.0.0.0:7331", true, true},
		{"192.168.1.10:7331", true, true},
		{"not-a-host-port", false, false},
	}
	for _, c := range cases {
		err := validateListenAddr(c.addr, c.token)
		if (err == nil) != c.ok {
			t.Fatalf("validateListenAddr(%q, token=%v) err=%v want ok=%v", c.addr, c.token, err, c.ok)
		}
	}
}

func TestAPIConfigHealth(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PRAXION_SYSTEM_APIS", filepath.Join(t.TempDir(), "missing.json"))
	a := &App{root: root}
	scope, err := a.apiConfigHealth()
	if err != nil || scope != "none configured" {
		t.Fatalf("expected none configured: scope=%q err=%v", scope, err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".praxion"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".praxion", "apis.json"), []byte(`{"schema_version":1,"endpoints":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.apiConfigHealth(); err == nil {
		t.Fatal("invalid local api config must surface as a doctor error")
	}
}
