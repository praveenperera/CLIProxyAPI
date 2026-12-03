package auth

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/affinity"
	domain "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/quota"
)

// quotaClearFixture registers an OAuth credential whose usage endpoint reports the used percent
// of a weekly and a five-hour window set through the returned function
func quotaClearFixture(t *testing.T) (*Manager, string, string, func(weekly, session int), *atomic.Int32) {
	t.Helper()
	m, e, _, model, ids := affinityFixture(t)
	id := ids[0]
	a, _ := m.GetByID(id)
	a.Attributes = map[string]string{AttributeAuthKind: AuthKindOAuth}
	a.Metadata = map[string]any{"account_id": id, "oauth_provenance": testProvenance(t, id, "current"), "access_token": "current"}
	if _, err := m.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	var weeklyUsed, sessionUsed atomic.Int32
	reads := &atomic.Int32{}
	e.usage = func(context.Context, *Auth, *http.Request) (*http.Response, error) {
		reads.Add(1)
		primary := fmt.Sprintf(`"primary_window":{"used_percent":%d,"limit_window_seconds":18000,"reset_after_seconds":3600}`, sessionUsed.Load())
		body := `{"rate_limit":{` + primary + `}}`
		if weekly := weeklyUsed.Load(); weekly >= 0 {
			body = fmt.Sprintf(`{"rate_limit":{%s,"secondary_window":{"used_percent":%d,"limit_window_seconds":604800,"reset_after_seconds":400000}}}`, primary, weekly)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	set := func(weekly, session int) { weeklyUsed.Store(int32(weekly)); sessionUsed.Store(int32(session)) }
	return m, id, model, set, reads
}

// markQuotaCooldown records a 429 that cools the model down until the weekly reset, as a
// Claude weekly-limit rejection does
func markQuotaCooldown(t *testing.T, m *Manager, id, model string) {
	t.Helper()
	wait := 113 * time.Hour
	m.MarkResult(context.Background(), currentResult(t, m, Result{
		AuthID: id, Provider: "codex", Model: model, RetryAfter: &wait,
		Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate_limit_error"},
	}))
	if !quotaBlocked(t, m, id, model) {
		t.Fatal("429 did not leave a quota cooldown")
	}
}

// currentResult stamps a result with the credential version the fixture's metadata update
// produced, so it is not discarded as a result from a replaced credential
func currentResult(t *testing.T, m *Manager, result Result) Result {
	t.Helper()
	a, ok := m.GetByID(result.AuthID)
	if !ok {
		t.Fatal("auth missing")
	}
	result.RegistrationEpoch = a.RegistrationEpoch
	result.CredentialVersion = a.CredentialVersion
	return result
}

func quotaBlocked(t *testing.T, m *Manager, id, model string) bool {
	t.Helper()
	a, ok := m.GetByID(id)
	if !ok {
		t.Fatal("auth missing")
	}
	blocked, _, _ := isAuthBlockedForModel(a, model, time.Now())
	return blocked && hasQuotaCooldown(a, time.Now())
}

// The live failure: a weekly limit was hit, the account's limits were then reset upstream, and
// every request kept failing locally until a restart. The next usage read must lift the cooldown
func TestQuotaPollClearsCooldownAfterUpstreamReset(t *testing.T) {
	m, id, model, setUsage, _ := quotaClearFixture(t)
	setUsage(99, 40)
	if got := m.pollQuotaCredential(context.Background(), id, m.affinityRuntime); got != QuotaRefreshRecorded {
		t.Fatalf("first read = %q, want recorded", got)
	}
	markQuotaCooldown(t, m, id, model)

	setUsage(100, 40)
	m.pollQuotaCredential(context.Background(), id, m.affinityRuntime)
	if !quotaBlocked(t, m, id, model) {
		t.Fatal("an exhausted weekly reading cleared the cooldown")
	}

	setUsage(0, 40)
	if got := m.pollQuotaCredential(context.Background(), id, m.affinityRuntime); got != QuotaRefreshRecorded {
		t.Fatalf("read after reset = %q, want recorded", got)
	}
	if quotaBlocked(t, m, id, model) {
		t.Fatal("cooldown survived a usage read showing the weekly limit was reset")
	}
}

// A credential that stays limited must never be cleared, or every poll would release requests
// into another 429
func TestQuotaPollKeepsCooldownWithoutResetEvidence(t *testing.T) {
	cases := []struct {
		name            string
		before          [2]int
		after           [][2]int
		wantClearedLast bool
	}{
		// headroom left but the 429 came from a limit the usage read does not show
		{name: "unchanged headroom", before: [2]int{60, 30}, after: [][2]int{{60, 30}, {61, 31}, {60, 30}}},
		// the five-hour window resets while the weekly window is still exhausted
		{name: "session reset under exhausted week", before: [2]int{100, 90}, after: [][2]int{{100, 0}, {100, 0}}},
		// rounding jitter between readings is not a reset
		{name: "small rise", before: [2]int{98, 50}, after: [][2]int{{93, 50}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, id, model, setUsage, _ := quotaClearFixture(t)
			setUsage(tc.before[0], tc.before[1])
			m.pollQuotaCredential(context.Background(), id, m.affinityRuntime)
			markQuotaCooldown(t, m, id, model)
			for _, usage := range tc.after {
				setUsage(usage[0], usage[1])
				if got := m.pollQuotaCredential(context.Background(), id, m.affinityRuntime); got != QuotaRefreshRecorded {
					t.Fatalf("read = %q, want recorded", got)
				}
				if !quotaBlocked(t, m, id, model) {
					t.Fatalf("usage %v cleared the cooldown", usage)
				}
			}
		})
	}
}

// A reset seen while no quota cooldown is active must leave other cooldowns alone
func TestQuotaPollResetLeavesNonQuotaCooldowns(t *testing.T) {
	m, id, model, setUsage, _ := quotaClearFixture(t)
	setUsage(100, 40)
	m.pollQuotaCredential(context.Background(), id, m.affinityRuntime)
	m.MarkResult(context.Background(), currentResult(t, m, Result{
		AuthID: id, Provider: "codex", Model: model,
		Error: &Error{HTTPStatus: http.StatusBadGateway, Message: "bad gateway"},
	}))
	a, _ := m.GetByID(id)
	if blocked, _, _ := isAuthBlockedForModel(a, model, time.Now()); !blocked {
		t.Fatal("502 did not cool the model down")
	}
	setUsage(0, 40)
	m.pollQuotaCredential(context.Background(), id, m.affinityRuntime)
	a, _ = m.GetByID(id)
	if blocked, _, _ := isAuthBlockedForModel(a, model, time.Now()); !blocked {
		t.Fatal("a quota reset cleared a transient-error cooldown")
	}
}

// The manual clear must lift cooldowns, drop the stale exhausted reading and usage-read backoff,
// and store a fresh reading before it returns
func TestClearCooldownsClearsStateAndRereadsUsage(t *testing.T) {
	m, id, model, setUsage, reads := quotaClearFixture(t)
	setUsage(100, 40)
	m.pollQuotaCredential(context.Background(), id, m.affinityRuntime)
	markQuotaCooldown(t, m, id, model)
	m.backOffQuotaPoll(m.affinityRuntime, id, time.Hour)
	if got := m.pollQuotaCredential(context.Background(), id, m.affinityRuntime); got != QuotaRefreshSkipped {
		t.Fatalf("read under backoff = %q, want skipped", got)
	}

	setUsage(0, 0)
	before := reads.Load()
	cleared, err := m.ClearCooldowns(context.Background(), []string{id, "missing-auth"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cleared) != 1 || cleared[0].Auth.ID != id {
		t.Fatalf("cleared = %+v, want only %s", cleared, id)
	}
	if cleared[0].Quota != QuotaRefreshRecorded {
		t.Fatalf("quota refresh = %q, want recorded", cleared[0].Quota)
	}
	if got := reads.Load() - before; got != 1 {
		t.Fatalf("usage reads during clear = %d, want 1", got)
	}
	if quotaBlocked(t, m, id, model) {
		t.Fatal("cooldown survived the manual clear")
	}
	m.affinityMu.Lock()
	_, backedOff := m.affinityRuntime.pollBackoff[id]
	m.affinityMu.Unlock()
	if backedOff {
		t.Fatal("usage-read backoff survived the manual clear")
	}
	view, err := m.QuotaView(id, model)
	if err != nil {
		t.Fatal(err)
	}
	if view.Denied() {
		t.Fatal("the exhausted reading survived the manual clear")
	}
}

// Without the quota profile the manual clear still lifts cooldowns and makes no usage read
func TestClearCooldownsWithoutQuotaProfile(t *testing.T) {
	m := NewManager(nil, nil, nil)
	next := time.Now().Add(time.Hour)
	a := &Auth{
		ID: "clear-no-profile", Provider: "claude", Status: StatusActive,
		ModelStates: map[string]*ModelState{"claude-x": {
			Status: StatusError, Unavailable: true, NextRetryAfter: next,
			Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: next},
		}},
	}
	if _, err := m.Register(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	cleared, err := m.ClearCooldowns(context.Background(), []string{a.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(cleared) != 1 || cleared[0].Quota != QuotaRefreshSkipped {
		t.Fatalf("cleared = %+v, want one skipped refresh", cleared)
	}
	if got, _ := m.GetByID(a.ID); hasQuotaCooldown(got, time.Now()) {
		t.Fatal("cooldown survived the manual clear")
	}
}

// Response headers can report a window exhausted while the usage endpoint still shows headroom.
// Comparing a usage read against such a header reading would look like a reset on every poll and
// release the credential into another 429 each time
func TestQuotaPollIgnoresHeaderReadingsForResetDetection(t *testing.T) {
	m, id, model, setUsage, _ := quotaClearFixture(t)
	setUsage(85, 40)
	m.pollQuotaCredential(context.Background(), id, m.affinityRuntime)
	markQuotaCooldown(t, m, id, model)
	for range 3 {
		lease, err := m.QuotaLease(id)
		if err != nil {
			t.Fatal(err)
		}
		scope, _ := domain.SharedCredential("generation")
		exhausted, _ := domain.Fraction(0, domain.ComparisonKey{})
		header, err := domain.NewSnapshot(domain.SnapshotInput{
			Credential: lease.Credential(), Source: domain.PassiveHTTP, ObservedAt: time.Now(),
			Windows: []domain.WindowInput{{ID: "secondary", Scope: scope, Remaining: exhausted}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !m.ObserveQuota(lease, header) {
			t.Fatal("header reading was not recorded")
		}
		if got := m.pollQuotaCredential(context.Background(), id, m.affinityRuntime); got != QuotaRefreshRecorded {
			t.Fatalf("read = %q, want recorded", got)
		}
		if !quotaBlocked(t, m, id, model) {
			t.Fatal("an unchanged usage read after a header reading cleared the cooldown")
		}
	}
}

// Only Claude and Codex have a usage endpoint; a manual clear of another OAuth credential makes
// no usage read and must not report one as failed
func TestClearCooldownsSkipsProvidersWithoutUsageReads(t *testing.T) {
	m, id, _, setUsage, _ := quotaClearFixture(t)
	setUsage(10, 10)
	other := &Auth{ID: t.Name() + "-gemini", Provider: "gemini", Status: StatusActive, Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}}
	if _, err := m.Register(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	cleared, err := m.ClearCooldowns(context.Background(), []string{id, other.ID})
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]QuotaRefresh)
	for _, result := range cleared {
		got[result.Auth.ID] = result.Quota
	}
	if got[id] != QuotaRefreshRecorded || got[other.ID] != QuotaRefreshSkipped {
		t.Fatalf("quota refresh = %v, want %s recorded and %s skipped", got, id, other.ID)
	}
}

// A reply that leaves out the exhausted weekly window must not erase its baseline, or the
// reset in the next reply would go unseen
func TestQuotaPollKeepsBaselineAcrossPartialReplies(t *testing.T) {
	m, id, model, setUsage, _ := quotaClearFixture(t)
	setUsage(100, 40)
	m.pollQuotaCredential(context.Background(), id, m.affinityRuntime)
	markQuotaCooldown(t, m, id, model)
	setUsage(-1, 40)
	m.pollQuotaCredential(context.Background(), id, m.affinityRuntime)
	if !quotaBlocked(t, m, id, model) {
		t.Fatal("a reply without the weekly window cleared the cooldown")
	}
	setUsage(0, 40)
	m.pollQuotaCredential(context.Background(), id, m.affinityRuntime)
	if quotaBlocked(t, m, id, model) {
		t.Fatal("the weekly reset after a partial reply was missed")
	}
}

// Header readings newer than a usage read make the routing cache reject it, but the read still
// belongs to the current credential and must still detect the reset
func TestQuotaPollDetectsResetWhenRoutingCacheRejectsRead(t *testing.T) {
	m, id, model, setUsage, _ := quotaClearFixture(t)
	setUsage(100, 40)
	m.pollQuotaCredential(context.Background(), id, m.affinityRuntime)
	markQuotaCooldown(t, m, id, model)
	// a clock behind the read's receipt time makes ObserveQuota refuse it as not yet received
	behind := time.Now().Add(-time.Minute)
	m.affinityMu.Lock()
	m.affinityRuntime.now = func() time.Time { return behind }
	m.affinityMu.Unlock()
	setUsage(0, 40)
	// nothing reached the routing cache, so the read reports failed even though it cleared
	if got := m.pollQuotaCredential(context.Background(), id, m.affinityRuntime); got != QuotaRefreshFailed {
		t.Fatalf("read = %q, want failed", got)
	}
	if quotaBlocked(t, m, id, model) {
		t.Fatal("a read the routing cache refused did not clear the cooldown after a reset")
	}
}

// A credential replaced under the same auth ID is another account and gets no baseline from the
// one it replaced; the same account keeps its baseline
func TestPollBaselineBelongsToOneAccount(t *testing.T) {
	m, id, _, setUsage, _ := quotaClearFixture(t)
	setUsage(100, 40)
	m.pollQuotaCredential(context.Background(), id, m.affinityRuntime)
	lease, err := m.QuotaLease(id)
	if err != nil {
		t.Fatal(err)
	}
	reading := func(t *testing.T, ref affinity.CredentialRef) map[string]pollWindow {
		t.Helper()
		scope, _ := domain.SharedCredential("generation")
		half, _ := domain.Fraction(0.5, domain.ComparisonKey{})
		s, errSnapshot := domain.NewSnapshot(domain.SnapshotInput{
			Credential: ref, Source: domain.ExistingUsageGET, ObservedAt: time.Now(),
			Windows: []domain.WindowInput{{ID: "primary", Scope: scope, Remaining: half}},
		})
		if errSnapshot != nil {
			t.Fatal(errSnapshot)
		}
		return m.swapPollReading(id, ref, s)
	}
	other, err := affinity.NewCredentialRef("codex", id, [32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	if previous := reading(t, other); previous != nil {
		t.Fatalf("replacement account inherited baseline %v", previous)
	}
	if previous := reading(t, other); previous["primary"].remaining != 0.5 {
		t.Fatalf("same account baseline = %v, want primary 0.5", previous)
	}
	if previous := reading(t, lease.Credential()); previous != nil {
		t.Fatalf("original account inherited the replacement's baseline %v", previous)
	}
}

// A reply that leaves out the exhausted weekly window must not let a five-hour reset release a
// credential the weekly limit still blocks
func TestQuotaPollKeepsOmittedExhaustedWindowBlocking(t *testing.T) {
	m, id, model, setUsage, _ := quotaClearFixture(t)
	setUsage(100, 90)
	m.pollQuotaCredential(context.Background(), id, m.affinityRuntime)
	markQuotaCooldown(t, m, id, model)
	setUsage(-1, 0)
	m.pollQuotaCredential(context.Background(), id, m.affinityRuntime)
	if !quotaBlocked(t, m, id, model) {
		t.Fatal("a five-hour reset cleared the cooldown while the omitted weekly window was exhausted")
	}
}
