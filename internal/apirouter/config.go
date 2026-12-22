// Package apirouter implements API-centric performance routing: independent
// evaluation of API endpoints (not just model names), dual-scope configuration
// and experience history, free/paid authorization, and explainable endpoint
// selection.
package apirouter

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const SchemaVersion = 1

// Billing classes for endpoints.
const (
	BillingFree = "FREE"
	BillingPaid = "PAID"
)

// Endpoint is one independently identifiable API endpoint exposing a model.
// Credentials are referenced by environment variable name and never stored.
type Endpoint struct {
	ID               string   `json:"id"`
	Provider         string   `json:"provider"`
	BaseURL          string   `json:"base_url"`
	Model            string   `json:"model"`
	ModelVersion     string   `json:"model_version,omitempty"`
	APIKeyEnv        string   `json:"api_key_env,omitempty"`
	PromptCache      string   `json:"prompt_cache,omitempty"`
	Billing          string   `json:"billing"` // FREE or PAID
	Capabilities     []string `json:"capabilities,omitempty"`
	Categories       []string `json:"categories,omitempty"` // task categories served
	ContextWindow    int      `json:"context_window,omitempty"`
	CostPer1KIn      float64  `json:"cost_per_1k_in,omitempty"`
	CostPer1KOut     float64  `json:"cost_per_1k_out,omitempty"`
	CacheCostPer1KIn float64  `json:"cache_cost_per_1k_in,omitempty"`
	MaxOutput        int      `json:"max_output,omitempty"`
}

// Config is the content of an apis.json file.
type Config struct {
	SchemaVersion int        `json:"schema_version"`
	Endpoints     []Endpoint `json:"endpoints"`
}

// Validate checks schema version, identity uniqueness and required fields.
func (c Config) Validate() error {
	if c.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported apis schema_version %d (expected %d)", c.SchemaVersion, SchemaVersion)
	}
	if len(c.Endpoints) == 0 {
		return errors.New("apis configuration has no endpoints")
	}
	seen := map[string]bool{}
	for i, e := range c.Endpoints {
		if strings.TrimSpace(e.ID) == "" {
			return fmt.Errorf("endpoint #%d missing id", i)
		}
		if seen[e.ID] {
			return fmt.Errorf("duplicate endpoint id %q", e.ID)
		}
		seen[e.ID] = true
		if e.Provider == "" || e.BaseURL == "" || e.Model == "" {
			return fmt.Errorf("endpoint %q missing provider, base_url or model", e.ID)
		}
		if !strings.HasPrefix(e.BaseURL, "http://") && !strings.HasPrefix(e.BaseURL, "https://") {
			return fmt.Errorf("endpoint %q base_url must be http(s)", e.ID)
		}
		switch strings.ToUpper(strings.TrimSpace(e.Billing)) {
		case BillingFree, BillingPaid:
		default:
			return fmt.Errorf("endpoint %q invalid billing %q (expected FREE or PAID)", e.ID, e.Billing)
		}
		if e.CostPer1KIn < 0 || e.CostPer1KOut < 0 || e.CacheCostPer1KIn < 0 {
			return fmt.Errorf("endpoint %q has negative cost", e.ID)
		}
		if e.MaxOutput < 0 || e.ContextWindow < 0 {
			return fmt.Errorf("endpoint %q has negative limit", e.ID)
		}
		if e.APIKeyEnv != "" && strings.ContainsAny(e.APIKeyEnv, " \t\n=/$") {
			return fmt.Errorf("endpoint %q has invalid api_key_env name", e.ID)
		}
	}
	return nil
}

// Resolved describes which configuration source is active and why.
type Resolved struct {
	Scope  string `json:"scope"` // "project", "system" or "none"
	Path   string `json:"path,omitempty"`
	Reason string `json:"reason"`
	Config Config `json:"config"`
}

// SystemConfigPath returns the platform-independent system API config path.
// PRAXION_SYSTEM_APIS overrides it (useful for tests and portable setups).
func SystemConfigPath() (string, error) {
	if v := os.Getenv("PRAXION_SYSTEM_APIS"); v != "" {
		return v, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "praxion", "apis.json"), nil
}

// ProjectConfigPath returns the project-local API config path.
func ProjectConfigPath(workspaceRoot string) string {
	return filepath.Join(workspaceRoot, ".praxion", "apis.json")
}

// ResolveConfig applies the deterministic dual-scope rules:
//  1. a valid project-local apis.json completely replaces the system config;
//  2. absent project config uses the system config;
//  3. an invalid project config is an explicit error, never a silent fallback.
func ResolveConfig(workspaceRoot string) (Resolved, error) {
	projectPath := ProjectConfigPath(workspaceRoot)
	if b, err := os.ReadFile(projectPath); err == nil {
		cfg, verr := parseConfig(b)
		if verr != nil {
			return Resolved{}, fmt.Errorf("project api config %s is invalid: %w", projectPath, verr)
		}
		return Resolved{Scope: "project", Path: projectPath, Reason: "project-local .praxion/apis.json replaces system configuration", Config: cfg}, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return Resolved{}, fmt.Errorf("read project api config: %w", err)
	}
	sysPath, err := SystemConfigPath()
	if err != nil {
		return Resolved{}, err
	}
	if b, err := os.ReadFile(sysPath); err == nil {
		cfg, verr := parseConfig(b)
		if verr != nil {
			return Resolved{}, fmt.Errorf("system api config %s is invalid: %w", sysPath, verr)
		}
		return Resolved{Scope: "system", Path: sysPath, Reason: "no project-local api config; using system configuration", Config: cfg}, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return Resolved{}, fmt.Errorf("read system api config: %w", err)
	}
	return Resolved{Scope: "none", Reason: "no project or system api configuration found", Config: Config{SchemaVersion: SchemaVersion}}, nil
}

func parseConfig(b []byte) (Config, error) {
	var cfg Config
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ValidateConfigFile validates a config file without modifying it.
func ValidateConfigFile(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	_, err = parseConfig(b)
	return err
}
