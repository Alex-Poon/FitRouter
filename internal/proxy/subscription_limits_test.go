package proxy_test

import (
	"context"
	"net/http"
	"testing"

	"workweave/router/internal/providers"
	"workweave/router/internal/proxy"
	"workweave/router/internal/router"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// selfHostSubCtx returns a ctx carrying only a Claude subscription token — no
// per-installation usage-bypass config — modelling a self-hosted request where
// the gate, if any, comes from the deployment-wide default.
func selfHostSubCtx() context.Context {
	return context.WithValue(context.Background(), proxy.AnthropicSubscriptionContextKey{}, bypassSubToken)
}

// --- Gap A: deployment-wide usage-bypass default (self-hosted) --------------

// TestUsageBypassDefault_BelowThreshold_Bypasses: with no per-installation
// config but a deployment-wide default (ROUTER_USAGE_BYPASS_THRESHOLD), a
// self-hosted request under the default threshold must bypass the scorer and
// serve the requested model on the subscription.
func TestUsageBypassDefault_BelowThreshold_Bypasses(t *testing.T) {
	svc, fr, _ := bypassFixture(t, 0.20)
	svc = svc.WithUsageBypassDefault(0.80)
	rec, req, body := bypassRequest(t)

	require.NoError(t, svc.ProxyMessages(selfHostSubCtx(), body, rec, req))

	assert.Equal(t, 0, fr.routeCalls, "deployment-wide default must engage the gate while the subscription has headroom")
	assert.Equal(t, bypassRequestedMdl, rec.Header().Get("x-router-model"), "bypass must serve the caller-requested model")
	assert.Equal(t, "usage_bypass", rec.Header().Get("x-router-decision"))
}

// TestUsageBypassDefault_AtThreshold_EngagesRouting: once utilization crosses
// the deployment-wide default threshold the gate disengages and routing runs.
func TestUsageBypassDefault_AtThreshold_EngagesRouting(t *testing.T) {
	svc, fr, _ := bypassFixture(t, 0.90)
	svc = svc.WithUsageBypassDefault(0.80)
	rec, req, body := bypassRequest(t)

	require.NoError(t, svc.ProxyMessages(selfHostSubCtx(), body, rec, req))

	assert.Equal(t, 1, fr.routeCalls, "scorer must run once utilization crosses the deployment-wide threshold")
}

// TestUsageBypassDefault_InstallationConfigWins: a per-installation config on
// ctx takes precedence over the deployment-wide default. The default (0.99)
// would bypass at util 0.50; the installation threshold (0.40) must instead
// force routing — proving installation config, not the default, governs.
func TestUsageBypassDefault_InstallationConfigWins(t *testing.T) {
	svc, fr, _ := bypassFixture(t, 0.50)
	svc = svc.WithUsageBypassDefault(0.99)
	rec, req, body := bypassRequest(t)

	require.NoError(t, svc.ProxyMessages(bypassCtx(0.40), body, rec, req))

	assert.Equal(t, 1, fr.routeCalls, "per-installation threshold (0.40) must win over the deployment default (0.99)")
}

// TestUsageBypassDefault_Unset_EngagesRouting: without any default and without
// installation config the gate is off, so routing runs even with headroom.
func TestUsageBypassDefault_Unset_EngagesRouting(t *testing.T) {
	svc, fr, _ := bypassFixture(t, 0.20) // headroom, but no default configured
	rec, req, body := bypassRequest(t)

	require.NoError(t, svc.ProxyMessages(selfHostSubCtx(), body, rec, req))

	assert.Equal(t, 1, fr.routeCalls, "no default and no installation config means the gate stays off")
}

// --- Gap B: subscription-exhaustion failover --------------------------------

// exhaustionProvider returns a 429 (buffered, no bytes written) while the
// resolved credential is a subscription OAuth token, and a 200 success once the
// turn is retried on a paid (non-OAuth) credential. This is the realistic
// shape: the subscription upstream is rate-limited, the deployment key is not.
type exhaustionProvider struct {
	subCalls  int
	paidCalls int
	errBody   []byte
	okBody    []byte
}

func (p *exhaustionProvider) Proxy(ctx context.Context, _ router.Decision, _ providers.PreparedRequest, w http.ResponseWriter, _ *http.Request) error {
	if c := proxy.CredentialsFromContext(ctx); c != nil && c.OAuth {
		p.subCalls++
		return &providers.UpstreamErrorResponse{Status: http.StatusTooManyRequests, Headers: http.Header{}, Body: p.errBody}
	}
	p.paidCalls++
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(p.okBody)
	return nil
}

func (p *exhaustionProvider) Passthrough(context.Context, providers.PreparedRequest, http.ResponseWriter, *http.Request) error {
	return providers.ErrNotImplemented
}

// exhaustionFixture builds a service that routes a turn to the requested
// Anthropic model and dispatches it to a credential-aware fake. failoverOn
// toggles the opt-in feature; paidCred makes Anthropic deployment-keyed so a
// paid credential is available to retry on.
func exhaustionFixture(t *testing.T, failoverOn, paidCred bool) (*proxy.Service, *exhaustionProvider) {
	t.Helper()
	fr := &fakeRouter{decision: router.Decision{Provider: providers.ProviderAnthropic, Model: bypassRequestedMdl}}
	p := &exhaustionProvider{
		errBody: []byte(`{"error":{"message":"rate limited","type":"rate_limit_error"}}`),
		okBody:  []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"` + bypassRequestedMdl + `","content":[{"type":"text","text":"paid-ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`),
	}
	svc := proxy.NewService(fr, map[string]providers.Client{providers.ProviderAnthropic: p}, nil, false, nil, nil, false, providers.ProviderAnthropic, bypassRequestedMdl, nil)
	if paidCred {
		svc = svc.WithDeploymentKeyedProviders(map[string]struct{}{providers.ProviderAnthropic: {}})
	}
	if failoverOn {
		svc = svc.WithSubscriptionExhaustionFailover(true)
	}
	return svc, p
}

// TestSubscriptionExhaustionFailover_RetriesOnPaidCredential is the core
// contract: a subscription turn the upstream rate-limited (429) is retried on
// the paid credential and succeeds, so the caller never sees the 429.
func TestSubscriptionExhaustionFailover_RetriesOnPaidCredential(t *testing.T) {
	svc, p := exhaustionFixture(t, true, true)
	rec, req, body := bypassRequest(t)

	require.NoError(t, svc.ProxyMessages(selfHostSubCtx(), body, rec, req),
		"a 429 on the subscription must be rescued by the paid retry")

	assert.GreaterOrEqual(t, p.subCalls, 1, "the subscription credential must be tried first")
	assert.Equal(t, 1, p.paidCalls, "the turn must be retried exactly once on the paid credential")
	assert.Contains(t, rec.Body.String(), "paid-ok", "the paid retry's response must reach the client")
}

// TestSubscriptionExhaustionFailover_DisabledSurfaces429: with the feature off,
// the subscription 429 surfaces unchanged and no paid retry is attempted.
func TestSubscriptionExhaustionFailover_DisabledSurfaces429(t *testing.T) {
	svc, p := exhaustionFixture(t, false, true)
	rec, req, body := bypassRequest(t)

	err := svc.ProxyMessages(selfHostSubCtx(), body, rec, req)

	var ue *providers.UpstreamErrorResponse
	require.ErrorAs(t, err, &ue, "with failover off the upstream 429 must surface to the caller")
	assert.Equal(t, http.StatusTooManyRequests, ue.Status)
	assert.Equal(t, 0, p.paidCalls, "no paid retry when the feature is disabled")
}

// TestSubscriptionExhaustionFailover_NoPaidCredentialSurfaces429: the feature is
// on but no paid credential exists for the provider (no deployment key, no
// BYOK), so there is nothing to fall back to — the 429 must surface.
func TestSubscriptionExhaustionFailover_NoPaidCredentialSurfaces429(t *testing.T) {
	svc, p := exhaustionFixture(t, true, false)
	rec, req, body := bypassRequest(t)

	err := svc.ProxyMessages(selfHostSubCtx(), body, rec, req)

	var ue *providers.UpstreamErrorResponse
	require.ErrorAs(t, err, &ue, "without a paid credential the 429 must surface unchanged")
	assert.Equal(t, http.StatusTooManyRequests, ue.Status)
	assert.Equal(t, 0, p.paidCalls, "no paid retry when no paid credential is available")
}
