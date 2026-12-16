package gateway

import (
	"errors"
	"time"
)

const (
	providerTransientFailureThreshold = 2
	providerHealthRegistryLimit       = 4_096
	providerHealthRetention           = 24 * time.Hour
)

type providerHealthEntry struct {
	consecutiveFailures int
	blockedUntil        time.Time
	halfOpenInFlight    bool
	lastTouched         time.Time
}

type providerHealthCooldownError struct {
	retryDelay time.Duration
}

func (e *providerHealthCooldownError) Error() string {
	return "all configured AI provider candidates are cooling down"
}

func (e *providerHealthCooldownError) RetryDelay() time.Duration {
	if e == nil || e.retryDelay <= 0 {
		return time.Second
	}
	return e.retryDelay
}

func (*providerHealthCooldownError) PreserveTaskAttempt() bool { return true }
func (*providerHealthCooldownError) PauseTaskOnFailure() bool  { return false }
func (*providerHealthCooldownError) ProviderHealthCooldown() bool {
	return true
}

type providerHealthCooldownMarker interface {
	ProviderHealthCooldown() bool
}

// IsProviderHealthCooldown lets bounded quality loops distinguish a provider
// circuit that skipped every candidate from an ordinary transient request. A
// normal task retry still preserves its durable attempt; a quality loop may
// instead consume one of its own finite model slots and advance the sequence.
func IsProviderHealthCooldown(err error) bool {
	var marker providerHealthCooldownMarker
	return errors.As(err, &marker) && marker.ProviderHealthCooldown()
}

func providerHealthProfileKey(resolved resolvedModel) string {
	return "profile|" + resolvedProviderProfileIdentity(resolved)
}

func providerHealthCandidateKey(resolved resolvedModel) string {
	return "candidate|" + resolvedProviderCandidateIdentity(resolved)
}

func (gw *AIGateway) tryAcquireProviderHealth(
	resolved resolvedModel, now time.Time,
) (bool, time.Duration) {
	if gw == nil || !resolved.FailoverManaged {
		return true, 0
	}
	gw.providerHealthMu.Lock()
	defer gw.providerHealthMu.Unlock()
	if gw.providerHealth == nil {
		gw.providerHealth = make(map[string]providerHealthEntry)
	}

	keys := []string{providerHealthProfileKey(resolved), providerHealthCandidateKey(resolved)}
	var retryDelay time.Duration
	for _, key := range keys {
		entry, exists := gw.providerHealth[key]
		if !exists {
			continue
		}
		if entry.halfOpenInFlight {
			if time.Second > retryDelay {
				retryDelay = time.Second
			}
			continue
		}
		if now.Before(entry.blockedUntil) {
			wait := entry.blockedUntil.Sub(now)
			if wait > retryDelay {
				retryDelay = wait
			}
		}
	}
	if retryDelay > 0 {
		return false, retryDelay
	}

	// An expired circuit admits one half-open probe. Healthy candidates have no
	// blocked timestamp and remain fully concurrent under their normal rate limit.
	for _, key := range keys {
		entry, exists := gw.providerHealth[key]
		if !exists || entry.blockedUntil.IsZero() {
			continue
		}
		entry.halfOpenInFlight = true
		entry.lastTouched = now
		gw.providerHealth[key] = entry
	}
	return true, 0
}

func (gw *AIGateway) releaseProviderHealthProbe(resolved resolvedModel, now time.Time) {
	if gw == nil || !resolved.FailoverManaged {
		return
	}
	gw.providerHealthMu.Lock()
	defer gw.providerHealthMu.Unlock()
	for _, key := range []string{providerHealthProfileKey(resolved), providerHealthCandidateKey(resolved)} {
		entry, exists := gw.providerHealth[key]
		if !exists {
			continue
		}
		entry.halfOpenInFlight = false
		entry.lastTouched = now
		gw.providerHealth[key] = entry
	}
}

func (gw *AIGateway) recordProviderHealthSuccess(resolved resolvedModel) {
	if gw == nil || !resolved.FailoverManaged {
		return
	}
	gw.providerHealthMu.Lock()
	delete(gw.providerHealth, providerHealthProfileKey(resolved))
	delete(gw.providerHealth, providerHealthCandidateKey(resolved))
	gw.providerHealthMu.Unlock()
}

func (gw *AIGateway) recordProviderHealthFailure(
	resolved resolvedModel,
	configurationFailure bool,
	candidatePermanent bool,
	policy runtimeFailoverPolicy,
	now time.Time,
) {
	if gw == nil || !resolved.FailoverManaged {
		return
	}
	key := providerHealthCandidateKey(resolved)
	cooldown := time.Duration(0)
	immediate := candidatePermanent
	if configurationFailure {
		key = providerHealthProfileKey(resolved)
		cooldown = policy.ProfileCooldown
		immediate = true
	} else if candidatePermanent {
		cooldown = policy.CandidateCooldown
	} else {
		cooldown = policy.MaxDelay
		if cooldown < 30*time.Second {
			cooldown = 30 * time.Second
		}
		if policy.CandidateCooldown > 0 && cooldown > policy.CandidateCooldown {
			cooldown = policy.CandidateCooldown
		}
	}
	if cooldown <= 0 {
		cooldown = 30 * time.Second
	}

	gw.providerHealthMu.Lock()
	defer gw.providerHealthMu.Unlock()
	if gw.providerHealth == nil {
		gw.providerHealth = make(map[string]providerHealthEntry)
	}
	entry := gw.providerHealth[key]
	wasHalfOpen := entry.halfOpenInFlight && !entry.blockedUntil.IsZero()
	entry.halfOpenInFlight = false
	entry.consecutiveFailures++
	entry.lastTouched = now
	if immediate || wasHalfOpen || entry.consecutiveFailures >= providerTransientFailureThreshold {
		entry.blockedUntil = now.Add(cooldown)
	}
	gw.providerHealth[key] = entry

	// Release any half-open marker on the other scope as well. A candidate-level
	// failure must not leave its profile probe permanently occupied, and vice versa.
	otherKey := providerHealthProfileKey(resolved)
	if configurationFailure {
		otherKey = providerHealthCandidateKey(resolved)
	}
	if other, exists := gw.providerHealth[otherKey]; exists && other.halfOpenInFlight {
		other.halfOpenInFlight = false
		other.lastTouched = now
		gw.providerHealth[otherKey] = other
	}
	gw.pruneProviderHealthLocked(now)
}

func (gw *AIGateway) pruneProviderHealthLocked(now time.Time) {
	if len(gw.providerHealth) <= providerHealthRegistryLimit {
		return
	}
	for key, entry := range gw.providerHealth {
		if !entry.halfOpenInFlight && now.Sub(entry.lastTouched) > providerHealthRetention {
			delete(gw.providerHealth, key)
		}
	}
	for key, entry := range gw.providerHealth {
		if len(gw.providerHealth) <= providerHealthRegistryLimit/2 {
			break
		}
		if !entry.halfOpenInFlight && !now.Before(entry.blockedUntil) {
			delete(gw.providerHealth, key)
		}
	}
}

func providerConfigurationFailureIsCandidateScoped(err error, resolved resolvedModel) bool {
	if err == nil || !resolved.CatalogAuthenticated {
		return false
	}
	var configuration *ProviderConfigurationError
	return errors.As(err, &configuration) && configuration.StatusCode == 403
}

func providerHealthCooldownErrorFor(delay time.Duration) error {
	if delay <= 0 {
		delay = time.Second
	}
	return &providerHealthCooldownError{retryDelay: delay}
}
