package engine

import (
	"time"

	"praxion/internal/core"
	"praxion/internal/models"
)

// StoreBreaker is the persisted provider circuit breaker: health state lives in
// the authoritative state store, is shared by all workers, and survives
// process restarts.
type StoreBreaker struct {
	Store  core.Store
	Policy models.BreakerPolicy
}

var _ models.Breaker = StoreBreaker{}

func (b StoreBreaker) policy() models.BreakerPolicy {
	if b.Policy.Threshold <= 0 {
		return models.DefaultBreakerPolicy()
	}
	return b.Policy
}

// Allow atomically checks whether a provider may be called. OPEN providers are
// denied until their cooldown deadline, then transition to HALF_OPEN with a
// single claimed probe. Concurrent workers cannot both claim the probe or
// bypass an active cooldown because the decision is a CAS state update.
func (b StoreBreaker) Allow(provider string) (bool, int, string) {
	allowed, wait, state := true, 0, "CLOSED"
	err := b.Store.Update("ProviderBreakerAllow", func(st *core.State) error {
		now := time.Now().UTC()
		ph, ok := st.Providers[provider]
		if !ok || ph.State == "" || ph.State == "CLOSED" {
			return nil
		}
		p := b.policy()
		switch ph.State {
		case "OPEN":
			if ph.CooldownUntil != nil && now.Before(*ph.CooldownUntil) {
				wait = int(ph.CooldownUntil.Sub(now).Seconds() + 0.5)
				if wait <= 0 {
					wait = 1
				}
				allowed, state = false, "OPEN"
				return nil
			}
			ph.State = "HALF_OPEN"
			ph.HalfOpenProbeAt = &now
			st.Providers[provider] = ph
			allowed, state = true, "HALF_OPEN"
			return nil
		case "HALF_OPEN":
			if ph.HalfOpenProbeAt != nil && now.Sub(*ph.HalfOpenProbeAt) < p.ProbeTimeout {
				rest := p.ProbeTimeout - now.Sub(*ph.HalfOpenProbeAt)
				wait = int(rest.Seconds() + 0.5)
				if wait <= 0 {
					wait = 1
				}
				allowed, state = false, "HALF_OPEN"
				return nil
			}
			// Previous probe timed out without a recorded outcome: claim a
			// fresh bounded probe.
			ph.HalfOpenProbeAt = &now
			st.Providers[provider] = ph
			allowed, state = true, "HALF_OPEN"
			return nil
		}
		return nil
	})
	if err != nil {
		// Fail closed on state errors is unnecessary for availability; allow
		// the call and let the provider response decide.
		return true, 0, "UNKNOWN"
	}
	return allowed, wait, state
}

// RecordSuccess closes the circuit for the provider.
func (b StoreBreaker) RecordSuccess(provider string) {
	_ = b.Store.Update("ProviderBreakerSuccess", func(st *core.State) error {
		now := time.Now().UTC()
		ph := st.Providers[provider]
		ph.Provider = provider
		ph.State = "CLOSED"
		ph.ConsecutiveFailures = 0
		ph.CooldownUntil = nil
		ph.OpenedAt = nil
		ph.HalfOpenProbeAt = nil
		ph.LastSuccessAt = &now
		st.Providers[provider] = ph
		return nil
	})
}

// RecordFailure updates provider health and opens the circuit when the failure
// threshold is reached, a half-open probe failed, or the failure is an
// authentication/quota blocker. Cooldown is deterministic exponential backoff,
// extended by Retry-After, capped except for explicit Retry-After/Auth.
func (b StoreBreaker) RecordFailure(provider, kind string, retryAfter int) {
	_ = b.Store.Update("ProviderBreakerFailure", func(st *core.State) error {
		now := time.Now().UTC()
		p := b.policy()
		ph := st.Providers[provider]
		ph.Provider = provider
		if ph.State == "" {
			ph.State = "CLOSED"
		}
		ph.ConsecutiveFailures++
		ph.LastFailureKind = kind
		ph.LastFailureAt = &now
		open := ph.State == "HALF_OPEN"
		switch kind {
		case string(models.KindAuth), string(models.KindCredentialMissing), string(models.KindQuota):
			open = true
		default:
			if ph.ConsecutiveFailures >= p.Threshold {
				open = true
			}
		}
		if open {
			shift := ph.ConsecutiveFailures - 1
			if shift < 0 {
				shift = 0
			}
			if shift > 5 {
				shift = 5
			}
			cd := p.BaseCooldown * time.Duration(1<<shift)
			if cd > p.MaxCooldown {
				cd = p.MaxCooldown
			}
			if kind == string(models.KindAuth) || kind == string(models.KindCredentialMissing) {
				cd = p.AuthCooldown
			}
			if retryAfter > 0 {
				if racd := time.Duration(retryAfter) * time.Second; racd > cd {
					cd = racd
				}
			}
			until := now.Add(cd)
			ph.State = "OPEN"
			ph.CooldownUntil = &until
			ph.OpenedAt = &now
			ph.HalfOpenProbeAt = nil
		}
		st.Providers[provider] = ph
		return nil
	})
}

// router returns a copy of the configured router whose breaker is the
// persistent store breaker. The copy shares configuration but not mutable
// pointer fields of the original.
func (e Engine) router() *models.Router {
	if e.Router == nil {
		return nil
	}
	r := *e.Router
	r.Breaker = StoreBreaker{Store: e.Store}
	return &r
}

// ResetProviderHealth closes a provider circuit and clears its failure
// counters. It is the operator action taken after the external blocker (for
// example a credential or quota) has been resolved, so the preserved Task can
// resume without waiting out a stale cooldown.
func (e Engine) ResetProviderHealth(provider string) error {
	return e.Store.Update("ProviderBreakerReset", func(st *core.State) error {
		ph := st.Providers[provider]
		ph.Provider = provider
		ph.State = "CLOSED"
		ph.ConsecutiveFailures = 0
		ph.CooldownUntil = nil
		ph.OpenedAt = nil
		ph.HalfOpenProbeAt = nil
		ph.LastFailureKind = ""
		st.Providers[provider] = ph
		return nil
	})
}
