package apirouter

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"praxion/internal/models"
)

// EndpointByID returns the configured endpoint.
func (c Config) EndpointByID(id string) (Endpoint, bool) {
	for _, e := range c.Endpoints {
		if e.ID == id {
			return e, true
		}
	}
	return Endpoint{}, false
}

// ModelsConfig converts endpoints into an independent models.Router config:
// each endpoint gets its own provider and profile keyed by endpoint ID so two
// endpoints exposing the same model remain independent.
func (c Config) ModelsConfig() models.Config {
	mc := models.Config{}
	for _, e := range c.Endpoints {
		mc.Providers = append(mc.Providers, models.Provider{
			Name: e.ID, BaseURL: e.BaseURL, APIKeyEnv: e.APIKeyEnv, PromptCache: e.PromptCache,
		})
		mc.Models = append(mc.Models, models.Profile{
			Name: e.ID, Provider: e.ID, Capabilities: e.Capabilities,
			ContextWindow: e.ContextWindow, CostPer1KIn: e.CostPer1KIn, CostPer1KOut: e.CostPer1KOut,
			CacheCostPer1KIn: e.CacheCostPer1KIn, MaxOutput: e.MaxOutput,
		})
	}
	return mc
}

// ModelRouter builds a models.Router for endpoint-ID routing. Endpoint model
// names are preserved in observations separately from the routing key.
func (r *Router) ModelRouter(secretsPath string) (*models.Router, error) {
	mr, err := models.NewRouter(r.Cfg.ModelsConfig())
	if err != nil {
		return nil, err
	}
	if secretsPath != "" {
		mr.Secrets = models.SecretsFile{Path: secretsPath}
	}
	return mr, nil
}

// ChatEndpoint calls one specific endpoint by ID using its model name on the
// wire. The endpoint's independent provider entry prevents cross-endpoint
// cache or breaker sharing.
func (r *Router) ChatEndpoint(ctx context.Context, endpointID string, mr *models.Router, messages []models.Message, maxTokens int) (models.ChatResult, error) {
	e, ok := r.Cfg.EndpointByID(endpointID)
	if !ok {
		return models.ChatResult{}, fmt.Errorf("endpoint %q not configured", endpointID)
	}
	// Build a one-endpoint router so the wire model name is the real model and
	// not the endpoint ID. Provider key is the endpoint ID for isolation.
	single := Config{SchemaVersion: SchemaVersion, Endpoints: []Endpoint{e}}
	mcfg := single.ModelsConfig()
	if len(mcfg.Models) == 1 {
		mcfg.Models[0].Name = e.Model
	}
	sr, err := models.NewRouter(mcfg)
	if err != nil {
		return models.ChatResult{}, err
	}
	if mr != nil {
		sr.Secrets = mr.Secrets
	} else if secretsPath := os.Getenv("PRAXION_SECRETS"); secretsPath != "" {
		sr.Secrets = models.SecretsFile{Path: secretsPath}
	} else if dir, derr := os.UserConfigDir(); derr == nil {
		sr.Secrets = models.SecretsFile{Path: filepath.Join(dir, "praxion", "secrets.json")}
	}
	sr.Breaker = nil // selection already accounted for availability
	return sr.Chat(ctx, e.Model, messages, maxTokens)
}

// RecordExecution records the same execution into both scopes with explicit
// provenance. Each scope is independent; the UNIQUE constraint prevents
// double-counting the same execution in the same scope.
func (r *Router) RecordExecution(projectID string, o Observation) error {
	if r.ProjectExp != nil && r.ProjectExp.Path != "" {
		po := o
		po.Scope = "project"
		if _, err := r.ProjectExp.Record(po); err != nil {
			return err
		}
	}
	if r.SystemExp != nil && r.SystemExp.Path != "" {
		so := o
		so.Scope = "system"
		if _, err := r.SystemExp.Record(so); err != nil {
			return err
		}
	}
	return nil
}

// RecordOutcome updates task outcome on observations for executionID in both
// configured scopes (no new samples, no double counting).
func (r *Router) RecordOutcome(executionID string, success, verified bool, quality float64, method string) {
	if r.ProjectExp != nil && r.ProjectExp.Path != "" {
		_ = r.ProjectExp.UpdateTaskOutcome("project", executionID, "", success, verified, quality, method)
	}
	if r.SystemExp != nil && r.SystemExp.Path != "" {
		_ = r.SystemExp.UpdateTaskOutcome("system", executionID, "", success, verified, quality, method)
	}
}

// RecordDecision stores a routing decision in the project experience database
// for auditability. Failures are non-fatal to execution callers.
func (r *Router) RecordDecision(projectID, taskID string, dec Decision) error {
	exp := r.ProjectExp
	if exp == nil || exp.Path == "" {
		exp = r.PaidAuth
	}
	if exp == nil || exp.Path == "" {
		return nil
	}
	_, err := exp.RecordDecision(projectID, taskID, dec)
	return err
}
