package models

import (
	"fmt"
	"sync"
	"time"
)

// Breaker is the provider health / circuit-breaker port. Praxion supplies a
// persisted implementation backed by the state store; tests may supply fakes.
// Allow must be atomic so concurrent workers cannot both claim a half-open
// probe or ignore an active cooldown.
type Breaker interface {
	Allow(provider string) (allowed bool, waitSeconds int, state string)
	RecordSuccess(provider string)
	RecordFailure(provider, kind string, retryAfter int)
}

// BreakerPolicy tunes circuit transitions.
type BreakerPolicy struct {
	Threshold    int           // consecutive transient failures before OPEN
	BaseCooldown time.Duration // first cooldown after opening
	MaxCooldown  time.Duration // cooldown ceiling
	AuthCooldown time.Duration // cooldown for credential/auth failures
	ProbeTimeout time.Duration // how long a half-open probe may stay outstanding
}

// DefaultBreakerPolicy returns conservative deterministic defaults.
func DefaultBreakerPolicy() BreakerPolicy {
	return BreakerPolicy{
		Threshold:    3,
		BaseCooldown: 2 * time.Second,
		MaxCooldown:  60 * time.Second,
		AuthCooldown: 60 * time.Second,
		ProbeTimeout: 30 * time.Second,
	}
}

// MemoryBreaker is an in-process breaker used when no persistent breaker is
// supplied (e.g. standalone router use in tests/CLI).
type MemoryBreaker struct {
	mu     sync.Mutex
	Policy BreakerPolicy
	state  map[string]memBreakerState
}

type memBreakerState struct {
	State    string
	Failures int
	Cooldown time.Time
	ProbeAt  time.Time
	LastKind string
}

// NewMemoryBreaker returns an in-memory breaker with the given policy.
func NewMemoryBreaker(p BreakerPolicy) *MemoryBreaker {
	if p.Threshold <= 0 {
		p = DefaultBreakerPolicy()
	}
	return &MemoryBreaker{Policy: p, state: map[string]memBreakerState{}}
}

func (m *MemoryBreaker) Allow(provider string) (bool, int, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	s := m.state[provider]
	switch s.State {
	case "OPEN":
		if now.Before(s.Cooldown) {
			return false, int(s.Cooldown.Sub(now).Seconds() + 0.5), "OPEN"
		}
		s.State = "HALF_OPEN"
		s.ProbeAt = now
		m.state[provider] = s
		return true, 0, "HALF_OPEN"
	case "HALF_OPEN":
		if now.Sub(s.ProbeAt) < m.Policy.ProbeTimeout {
			rest := m.Policy.ProbeTimeout - now.Sub(s.ProbeAt)
			return false, int(rest.Seconds() + 0.5), "HALF_OPEN"
		}
		s.ProbeAt = now
		m.state[provider] = s
		return true, 0, "HALF_OPEN"
	}
	return true, 0, "CLOSED"
}

func (m *MemoryBreaker) RecordSuccess(provider string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state[provider] = memBreakerState{State: "CLOSED"}
}

func (m *MemoryBreaker) RecordFailure(provider, kind string, retryAfter int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	s := m.state[provider]
	s.Failures++
	s.LastKind = kind
	open := s.State == "HALF_OPEN"
	if kind == string(KindAuth) || kind == string(KindCredentialMissing) || kind == string(KindQuota) {
		open = true
	} else if s.Failures >= m.Policy.Threshold {
		open = true
	}
	if open {
		cd := m.Policy.BaseCooldown * time.Duration(1<<minInt(s.Failures-1, 5))
		if kind == string(KindAuth) || kind == string(KindCredentialMissing) {
			cd = m.Policy.AuthCooldown
		}
		if retryAfter > 0 {
			if racd := time.Duration(retryAfter) * time.Second; racd > cd {
				cd = racd
			}
		}
		if cd > m.Policy.MaxCooldown && kind != string(KindRateLimited) && kind != string(KindAuth) {
			cd = m.Policy.MaxCooldown
		}
		s.State = "OPEN"
		s.Cooldown = now.Add(cd)
	}
	m.state[provider] = s
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// breakerFailure builds the classified failure for a locally denied call
// because the provider circuit is open or a half-open probe is outstanding.
func breakerFailure(provider, model, state string, waitSeconds int) *Failure {
	if waitSeconds <= 0 {
		waitSeconds = 1
	}
	return &Failure{
		Class: ClassTransient, Kind: KindProviderUnavail, Retryable: true,
		Provider: provider, Model: model, RetryAfter: waitSeconds,
		msg: fmt.Sprintf("provider %s: circuit %s (cooldown %ds); request not dispatched", provider, state, waitSeconds),
	}
}
