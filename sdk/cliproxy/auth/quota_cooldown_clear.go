package auth

import (
	"context"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/affinity"
	domain "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/quota"
	log "github.com/sirupsen/logrus"
)

// quotaResetRise is the smallest rise in a window's remaining fraction between two readings
// that counts as the provider resetting it. Usage only lowers remaining until a window resets,
// so the margin only has to absorb rounding
const quotaResetRise = 0.10

// quotaResetEpsilon absorbs float error in remaining fractions computed as 1 - used/100
const quotaResetEpsilon = 1e-9

// QuotaRefresh reports what the usage read that follows a cooldown clear did
type QuotaRefresh string

const (
	// QuotaRefreshRecorded stored a fresh usage reading
	QuotaRefreshRecorded QuotaRefresh = "recorded"
	// QuotaRefreshFailed attempted a usage read that stored nothing
	QuotaRefreshFailed QuotaRefresh = "failed"
	// QuotaRefreshSkipped made no usage read: quota polling is off, the credential has no
	// usage endpoint, or a read for it was already in flight
	QuotaRefreshSkipped QuotaRefresh = "skipped"
)

// CooldownClear is the outcome of clearing one credential's cached rate-limit state
type CooldownClear struct {
	// Auth is the credential after the clear
	Auth *Auth
	// Models lists the model states whose cooldowns were cleared
	Models []string
	// Quota reports the usage read made right after the clear
	Quota QuotaRefresh
}

// ClearCooldowns clears every cooldown on the given credentials, drops their cached quota
// readings and usage-read backoff, then reads their usage again at once. It is the manual
// counterpart of the automatic clear a poll makes when it sees the provider reset a limit.
// Unknown IDs are skipped
func (m *Manager) ClearCooldowns(ctx context.Context, ids []string) ([]CooldownClear, error) {
	if m == nil {
		return nil, nil
	}
	results := make([]CooldownClear, 0, len(ids))
	for _, id := range ids {
		updated, models, errReset := m.ResetQuota(ctx, id)
		if errReset != nil {
			return nil, fmt.Errorf("clear cooldowns for %s: %w", id, errReset)
		}
		if updated == nil {
			continue
		}
		m.forgetQuotaReadings(id)
		results = append(results, CooldownClear{Auth: updated, Models: models, Quota: QuotaRefreshSkipped})
	}
	m.affinityMu.Lock()
	r := m.affinityRuntime
	m.affinityMu.Unlock()
	if r == nil {
		return results, nil
	}
	// each read takes one of the poller's shared slots, so a clear of every credential
	// stays within the configured poll concurrency
	var wg sync.WaitGroup
	for i := range results {
		a := results[i].Auth
		if a.AuthKind() != AuthKindOAuth || a.Disabled || a.Status == StatusDisabled {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i].Quota = m.pollQuotaCredential(ctx, a.ID, r)
		}()
	}
	wg.Wait()
	return results, nil
}

// forgetQuotaReadings drops a credential's in-memory quota readings and usage-read backoff,
// so a stale exhausted reading cannot rank or block it and the next read is not deferred
func (m *Manager) forgetQuotaReadings(id string) {
	m.affinityMu.Lock()
	defer m.affinityMu.Unlock()
	r := m.affinityRuntime
	if r == nil {
		return
	}
	delete(r.observations, id)
	delete(r.pollBackoff, id)
	delete(r.pollReadings, id)
}

// pollReading is a credential's last usage read of each routing window
type pollReading struct {
	// ref ties the reading to one account, so a credential replaced under the same auth ID
	// starts without a baseline; token refreshes keep the account and the baseline
	ref     affinity.CredentialRef
	windows map[string]pollWindow
}

// pollWindow is one routing window's remaining fraction and reset time from a usage read
type pollWindow struct {
	remaining float64
	reset     time.Time
}

// swapPollReading records the routing windows from a usage read and returns the previous usage
// reads'. Response headers also update quota readings but can disagree with the usage endpoint,
// so reset detection compares usage reads only. A window a reply leaves out keeps its last
// reading, so a partial reply can neither hide a later reset nor an exhausted window
func (m *Manager) swapPollReading(id string, ref affinity.CredentialRef, observation domain.Snapshot) map[string]pollWindow {
	m.affinityMu.Lock()
	defer m.affinityMu.Unlock()
	r := m.affinityRuntime
	if r == nil {
		return nil
	}
	if r.pollReadings == nil {
		r.pollReadings = make(map[string]pollReading)
	}
	var previous map[string]pollWindow
	if stored, ok := r.pollReadings[id]; ok && stored.ref == ref {
		previous = stored.windows
	}
	next := maps.Clone(previous)
	if next == nil {
		next = make(map[string]pollWindow)
	}
	maps.Copy(next, pollWindows(observation))
	r.pollReadings[id] = pollReading{ref: ref, windows: next}
	return previous
}

// pollWindows returns the remaining fraction and reset time of each routing window in a usage read
func pollWindows(observation domain.Snapshot) map[string]pollWindow {
	windows := make(map[string]pollWindow)
	for _, w := range observation.Windows() {
		value, known := w.Remaining().Value()
		if w.Scope().Label() == "" && known && !w.Remaining().IsAmount() {
			reset, _ := w.ResetAt()
			windows[w.ID()] = pollWindow{remaining: value, reset: reset}
		}
	}
	return windows
}

// clearCooldownsAfterReset clears a credential's cooldowns when a usage read shows the provider
// reset one of its limits, so an early reset or extra usage bought upstream takes effect without
// a restart. It runs only for a credential cooling down after a quota error
func (m *Manager) clearCooldownsAfterReset(ctx context.Context, id string, previous map[string]pollWindow, observation domain.Snapshot) {
	if !quotaResetObserved(previous, observation, m.affinityNow()) {
		return
	}
	a, ok := m.GetByID(id)
	if !ok || a.Disabled || a.Status == StatusDisabled || !hasQuotaCooldown(a, time.Now()) {
		return
	}
	if _, _, errReset := m.ResetQuota(ctx, id); errReset != nil {
		log.WithError(errReset).Warnf("quota poll: %s limits were reset upstream, but clearing its cooldown failed", id)
		return
	}
	log.Infof("quota poll: %s limits were reset upstream; cleared its quota cooldown", id)
}

// quotaResetObserved reports whether a usage read shows a reset since the previous usage read: a
// routing window's remaining fraction rose by at least quotaResetRise and no routing window is
// exhausted, counting a window this reply leaves out at its last reading until its reset passes.
// Since usage only lowers remaining, each rise is a separate reset event; a credential that stays
// limited never shows one, so it is never cleared and retried on every poll
func quotaResetObserved(previous map[string]pollWindow, observation domain.Snapshot, now time.Time) bool {
	rose := false
	seen := make(map[string]bool)
	for _, w := range observation.Windows() {
		// a labelled window covers one model routing never reads, as in quota ranking
		if w.Scope().Label() != "" {
			continue
		}
		seen[w.ID()] = true
		if reset, ok := w.ResetAt(); ok && !reset.After(now) {
			continue
		}
		if allowed, ok := w.Allowed(); ok && !allowed {
			return false
		}
		value, known := w.Remaining().Value()
		if !known || w.Remaining().IsAmount() {
			continue
		}
		if value <= 0 {
			return false
		}
		before, ok := previous[w.ID()]
		if ok && value-before.remaining >= quotaResetRise-quotaResetEpsilon {
			rose = true
		}
	}
	for id, before := range previous {
		if !seen[id] && before.remaining <= 0 && (before.reset.IsZero() || before.reset.After(now)) {
			return false
		}
	}
	return rose
}

// hasQuotaCooldown reports whether a credential has an unexpired cooldown from a quota error
func hasQuotaCooldown(a *Auth, now time.Time) bool {
	for _, view := range CooldownSnapshotForAuth(a, now) {
		if view.Reason == "quota" || view.Reason == "credential_quota" {
			return true
		}
	}
	return false
}
