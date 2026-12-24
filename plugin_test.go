package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeHostClient struct {
	mu        sync.Mutex
	entries   []hostAuthFileEntry
	authJSON  map[string]json.RawMessage
	httpFn    func(req hostHTTPRequest) (hostHTTPResponse, error)
	httpCalls atomic.Int32
	listCalls atomic.Int32
	getCalls  map[string]int
}

func (f *fakeHostClient) listAuth(_ context.Context) ([]hostAuthFileEntry, error) {
	f.listCalls.Add(1)
	return append([]hostAuthFileEntry(nil), f.entries...), nil
}

func (f *fakeHostClient) getAuth(_ context.Context, authIndex string) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getCalls == nil {
		f.getCalls = make(map[string]int)
	}
	f.getCalls[authIndex]++
	if raw, ok := f.authJSON[authIndex]; ok {
		return raw, nil
	}
	return json.RawMessage(`{}`), nil
}

func (f *fakeHostClient) getAuthRuntime(_ context.Context, authIndex string) (hostAuthFileEntry, error) {
	for _, e := range f.entries {
		if e.AuthIndex == authIndex {
			return e, nil
		}
	}
	return hostAuthFileEntry{}, nil
}

func (f *fakeHostClient) doHTTP(_ context.Context, req hostHTTPRequest) (hostHTTPResponse, error) {
	f.httpCalls.Add(1)
	if f.httpFn != nil {
		return f.httpFn(req)
	}
	return hostHTTPResponse{StatusCode: http.StatusNotFound}, nil
}

func (f *fakeHostClient) log(string, string, map[string]any) {}

type fakeDynamicBridge struct {
	providers map[string]string
	quotas    map[string]cpaQuotaFetchResponse
	calls     atomic.Int32
}

func (b *fakeDynamicBridge) listQuotaProviders(_ context.Context, _, _ string) (map[string]string, error) {
	return b.providers, nil
}

func (b *fakeDynamicBridge) fetchPluginQuota(_ context.Context, _, _, authIndex string) (cpaQuotaFetchResponse, error) {
	b.calls.Add(1)
	if resp, ok := b.quotas[authIndex]; ok {
		return resp, nil
	}
	return cpaQuotaFetchResponse{}, upstreamError{Status: http.StatusNotFound, Message: "Not Found"}
}

func TestConfigSecondaryTokensAndFlexibleCacheTTL(t *testing.T) {
	plain := "super-secret-secondary-token-123"
	hashedSource := "another-secondary-token-456"
	sum := sha256.Sum256([]byte(hashedSource))

	cfgYAML := `
instance-id: oracle-arm-osaka
instance-label: Oracle Osaka ARM
cache-ttl: 180
refresh-cooldown: 10s
max-concurrency: 4
api-tokens:
  - "` + plain + `"
  - "sha256:` + hex.EncodeToString(sum[:]) + `"
`
	cfg, err := parsePluginConfigYAML(cfgYAML)
	if err != nil {
		t.Fatalf("parsePluginConfigYAML failed: %v", err)
	}
	if cfg.InstanceID != "oracle-arm-osaka" || cfg.InstanceLabel != "Oracle Osaka ARM" {
		t.Fatalf("unexpected instance info: %+v", cfg)
	}
	if cfg.CacheTTL != 180*time.Second {
		t.Fatalf("expected cache-ttl 180s from plain integer YAML, got %s", cfg.CacheTTL)
	}
	if !cfg.verifySecondaryToken(plain) {
		t.Fatal("expected plaintext token to verify")
	}
	if !cfg.verifySecondaryToken(hashedSource) {
		t.Fatal("expected sha256 token to verify")
	}
	if cfg.verifySecondaryToken("wrong-token-value") {
		t.Fatal("expected wrong token to be rejected")
	}

	// Verify cache-ttl-seconds and Go duration string forms.
	cfgSec, err := parsePluginConfigYAML("cache-ttl-seconds: 600\n")
	if err != nil || cfgSec.CacheTTL != 600*time.Second {
		t.Fatalf("expected cache-ttl-seconds 600s, got %s (err=%v)", cfgSec.CacheTTL, err)
	}
	cfgZero, err := parsePluginConfigYAML("cache-ttl: 0s\n")
	if err != nil || cfgZero.CacheTTL != 0 {
		t.Fatalf("expected cache-ttl 0s to disable caching, got %s (err=%v)", cfgZero.CacheTTL, err)
	}
	if _, err := parsePluginConfigYAML("api-tokens:\n  - short\n"); err == nil {
		t.Fatal("expected short api-token (<12 chars) to be rejected")
	}

	// Verify C-ABI lifecycle envelope decoding where config_yaml is Go []byte (base64 JSON string).
	encodedEnvelope, err := json.Marshal(lifecycleRequest{ConfigYAML: []byte(cfgYAML)})
	if err != nil {
		t.Fatalf("marshal lifecycleRequest: %v", err)
	}
	cfg2, err := decodeLifecycleConfig(encodedEnvelope)
	if err != nil {
		t.Fatalf("decodeLifecycleConfig failed: %v", err)
	}
	if cfg2.InstanceID != "oracle-arm-osaka" || !cfg2.verifySecondaryToken(plain) {
		t.Fatalf("unexpected decoded lifecycle config: %+v", cfg2)
	}
}

func TestResourceRouteBoundaryAndSecondaryGuard(t *testing.T) {
	// Registration must expose ONLY the passive static /panel resource route,
	// while all dynamic endpoints live strictly under /v0/management/...
	reg := managementRegistration()
	if len(reg.Resources) != 1 || reg.Resources[0].Path != resPanelPath {
		t.Fatalf("expected exactly one static resource route (%s), got %+v", resPanelPath, reg.Resources)
	}
	if len(reg.Routes) != 4 {
		t.Fatalf("expected 4 authenticated management routes, got %d", len(reg.Routes))
	}

	host := &fakeHostClient{}
	rt := newPluginRuntime(host, nil)

	// Static panel returns 200 HTML without invoking any host auth/HTTP callbacks.
	panelResp := rt.handleManagement(managementRequest{
		Method: http.MethodGet,
		Path:   fullResourcePrefix + resPanelPath,
	})
	if panelResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for static panel, got %d", panelResp.StatusCode)
	}
	if !strings.Contains(panelResp.Headers.Get("Content-Type"), "text/html") || !strings.Contains(string(panelResp.Body), "CPA Quota Hub") {
		t.Fatalf("unexpected static panel response: headers=%v", panelResp.Headers)
	}
	if host.listCalls.Load() != 0 || host.httpCalls.Load() != 0 {
		t.Fatalf("static panel must not invoke host callbacks (list=%d, http=%d)", host.listCalls.Load(), host.httpCalls.Load())
	}

	// Non-GET on static panel returns 405.
	if resp := rt.handleManagement(managementRequest{
		Method: http.MethodPost,
		Path:   fullResourcePrefix + resPanelPath,
	}); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for POST /panel, got %d", resp.StatusCode)
	}

	// Dynamic JSON routes must NOT exist under /v0/resource/plugins/...
	for _, forbidden := range []string{"/api/v1/quotas", "/api/v1/summary", "/api/v1/status", "/quotas"} {
		resp := rt.handleManagement(managementRequest{
			Method: http.MethodGet,
			Path:   fullResourcePrefix + forbidden,
		})
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404 for resource route %s, got %d", forbidden, resp.StatusCode)
		}
	}

	// Management API works without X-Quota-Token when api-tokens is unconfigured.
	resp := rt.handleManagement(managementRequest{
		Method:  http.MethodGet,
		Path:    fullMgmtPrefix + mgmtStatusRoute,
		Headers: http.Header{"Authorization": {"Bearer mgmt-key"}},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for management /status, got %d: %s", resp.StatusCode, string(resp.Body))
	}
	var st statusResponse
	if err := json.Unmarshal(resp.Body, &st); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if st.AuthMode != "management_key" || st.SecondaryTokenGuard {
		t.Fatalf("unexpected default status auth fields: %+v", st)
	}

	// Configure optional secondary api-tokens guard.
	token := "cpa-secondary-token-987654321"
	cfg, err := parsePluginConfigYAML("api-tokens:\n  - " + token + "\n")
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	rt.applyConfig(cfg)

	// Missing X-Quota-Token -> 401.
	if r := rt.handleManagement(managementRequest{
		Method:  http.MethodGet,
		Path:    fullMgmtPrefix + mgmtStatusRoute,
		Headers: http.Header{"Authorization": {"Bearer mgmt-key"}},
	}); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 when X-Quota-Token missing, got %d", r.StatusCode)
	}

	// Wrong X-Quota-Token -> 401.
	if r := rt.handleManagement(managementRequest{
		Method: http.MethodGet,
		Path:   fullMgmtPrefix + mgmtStatusRoute,
		Headers: http.Header{
			"Authorization": {"Bearer mgmt-key"},
			"X-Quota-Token": {"wrong-secondary-token"},
		},
	}); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 when X-Quota-Token invalid, got %d", r.StatusCode)
	}

	// Valid X-Quota-Token -> 200 with management_key+quota_token mode.
	okResp := rt.handleManagement(managementRequest{
		Method: http.MethodGet,
		Path:   fullMgmtPrefix + mgmtStatusRoute,
		Headers: http.Header{
			"Authorization": {"Bearer mgmt-key"},
			"X-Quota-Token": {token},
		},
	})
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for valid X-Quota-Token, got %d: %s", okResp.StatusCode, string(okResp.Body))
	}
	var st2 statusResponse
	_ = json.Unmarshal(okResp.Body, &st2)
	if st2.AuthMode != "management_key+quota_token" || !st2.SecondaryTokenGuard || st2.SecondaryTokenCount != 1 {
		t.Fatalf("unexpected guarded status response: %+v", st2)
	}
}

func TestMultiChannelAggregationSanitizationAndCacheHeaders(t *testing.T) {
	secretAccessToken := "eyJhbGciOiJSUzI1NiJ9.secret-codex-token-NEVER-LEAK"
	secretOpenCodeKey := "oc_sk_secret_opencode_key_NEVER_LEAK"
	secretEmail := "private-owner@example.com"

	host := &fakeHostClient{
		entries: []hostAuthFileEntry{
			{AuthIndex: "idx-codex-1", Provider: "codex", Name: "codex-owner.json", Email: secretEmail, Status: "active"},
			{AuthIndex: "idx-codex-dis", Provider: "codex", Name: "codex-old.json", Disabled: true, Status: "disabled"},
			{AuthIndex: "idx-ag-1", Provider: "antigravity", Name: "ag-owner.json", Email: secretEmail, ProjectID: "proj-123", Status: "active"},
			{AuthIndex: "idx-oc-1", Provider: "opencode-go", Name: "opencode-go.json", Label: "Main Go", Status: "active"},
			{AuthIndex: "idx-claude-1", Provider: "claude", Name: "claude.json", Email: secretEmail, Status: "active"},
			{AuthIndex: "idx-kiro-1", Provider: "kiro", Name: "kiro.json", Status: "active"},
			{AuthIndex: "idx-noise", Provider: "unknown", Name: "plugin-state-xyz.json", Status: "active"},
		},
		authJSON: map[string]json.RawMessage{
			"idx-codex-1":  json.RawMessage(`{"access_token":"` + secretAccessToken + `","account_id":"acct-123","plan_type":"prolite"}`),
			"idx-ag-1":     json.RawMessage(`{"access_token":"ag-secret-token","project_id":"proj-123","paid_tier":"ultra"}`),
			"idx-oc-1":     json.RawMessage(`{"api_key":"` + secretOpenCodeKey + `","type":"opencode-go"}`),
			"idx-claude-1": json.RawMessage(`{"access_token":"claude-secret-token"}`),
		},
		httpFn: func(req hostHTTPRequest) (hostHTTPResponse, error) {
			switch {
			case req.URL == codexQuotaURL:
				return hostHTTPResponse{
					StatusCode: 200,
					Body: []byte(`{
						"plan_type":"prolite",
						"rate_limit":{
							"primary_window":{"used_percent":94,"limit_window_seconds":604800,"reset_at":1798322274}
						},
						"credits":{"has_credits":false,"unlimited":false,"balance":"0"}
					}`),
				}, nil
			case req.URL == antigravityDailyURL:
				return hostHTTPResponse{
					StatusCode: 200,
					Body: []byte(`{
						"models":{
							"claude-opus-5-5-high":{"quotaInfo":{"remainingFraction":1.0,"resetTime":"2026-12-24T06:25:51Z"}},
							"gemini-2.5-flash":{"quotaInfo":{"remainingFraction":0.94,"resetTime":"2026-12-24T06:08:32Z"}}
						}
					}`),
				}, nil
			case req.URL == defaultOpenCodeBaseURL+"/usage":
				return hostHTTPResponse{
					StatusCode: 200,
					Body: []byte(`{
						"usage":{
							"rolling":{"percent":0,"resetsAt":"2026-12-24T06:25:10Z"},
							"weekly":{"percent":100,"resetsAt":"2026-12-28T00:00:00Z"},
							"monthly":{"percent":72,"resetsAt":"2027-01-19T02:00:29Z"}
						}
					}`),
				}, nil
			case req.URL == claudeQuotaURL:
				return hostHTTPResponse{
					StatusCode: 200,
					Body: []byte(`{
						"five_hour":{"utilization":25.0,"resets_at":"2026-12-24T12:00:00Z"},
						"seven_day":{"utilization":40.0,"resets_at":"2026-12-30T00:00:00Z"}
					}`),
				}, nil
			default:
				return hostHTTPResponse{StatusCode: 404}, nil
			}
		},
	}

	bridge := &fakeDynamicBridge{
		providers: map[string]string{
			"kiro": "kiro-ha",
		},
		quotas: map[string]cpaQuotaFetchResponse{
			"idx-kiro-1": {
				Subscription: &struct {
					Plan     string `json:"plan,omitempty"`
					TierName string `json:"tierName,omitempty"`
					TierID   string `json:"tierId,omitempty"`
				}{Plan: "Pro"},
				Summary: []quotaMetric{{Key: "credits_remaining", Label: "Credits Remaining", Value: 420, Format: "number"}},
				Groups: []struct {
					DisplayName string `json:"displayName,omitempty"`
					Buckets     []struct {
						Window            string  `json:"window,omitempty"`
						RemainingFraction float64 `json:"remainingFraction"`
						ResetTime         string  `json:"resetTime,omitempty"`
						Description       string  `json:"description,omitempty"`
					} `json:"buckets,omitempty"`
				}{
					{
						DisplayName: "Kiro",
						Buckets: []struct {
							Window            string  `json:"window,omitempty"`
							RemainingFraction float64 `json:"remainingFraction"`
							ResetTime         string  `json:"resetTime,omitempty"`
							Description       string  `json:"description,omitempty"`
						}{{Window: "monthly", RemainingFraction: 0.84, ResetTime: "2027-01-01T00:00:00Z"}},
					},
				},
			},
		},
	}

	clock := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	rt := newPluginRuntime(host, bridge)
	rt.nowFn = func() time.Time { return clock }

	cfg, err := parsePluginConfigYAML("instance-id: node-a\ncache-ttl: 5m\n")
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	rt.applyConfig(cfg)

	resp := rt.handleManagement(managementRequest{
		Method:  http.MethodGet,
		Path:    fullMgmtPrefix + mgmtQuotasRoute,
		Headers: http.Header{"Authorization": {"Bearer mgmt-secret-key"}},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(resp.Body))
	}
	if resp.Headers.Get("X-Quota-Cache") != "MISS" || resp.Headers.Get("X-Quota-Cache-Age") != "0" || resp.Headers.Get("X-Quota-Cache-TTL") != "300" {
		t.Fatalf("unexpected MISS cache headers: %v", resp.Headers)
	}

	// Disabled credentials must NEVER be fetched via getAuth or queried upstream.
	if host.getCalls["idx-codex-dis"] != 0 {
		t.Fatalf("disabled credential must not be read via getAuth, got %d calls", host.getCalls["idx-codex-dis"])
	}

	// Strict sanitization check: NO secret tokens, NO API keys, NO private email!
	bodyStr := string(resp.Body)
	for _, forbidden := range []string{secretAccessToken, secretOpenCodeKey, secretEmail, "ag-secret-token", "claude-secret-token", "mgmt-secret-key"} {
		if strings.Contains(bodyStr, forbidden) {
			t.Fatalf("SECURITY VIOLATION: response leaked %q", forbidden)
		}
	}

	var parsed quotaSnapshotResponse
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}

	if parsed.Summary.SkippedRecords != 1 {
		t.Fatalf("expected 1 skipped noise record, got %d", parsed.Summary.SkippedRecords)
	}
	if parsed.Summary.DisabledAccounts != 1 {
		t.Fatalf("expected 1 disabled account, got %d", parsed.Summary.DisabledAccounts)
	}
	if parsed.Summary.TotalAccounts != 5 {
		t.Fatalf("expected 5 active accounts (codex, ag, opencode-go, claude, kiro), got %d", parsed.Summary.TotalAccounts)
	}
	if parsed.Summary.AvailableAccounts != 5 {
		t.Fatalf("expected 5 available accounts, got %d", parsed.Summary.AvailableAccounts)
	}
	if parsed.Cache.Hit || parsed.Cache.AgeSeconds != 0 || parsed.Cache.RemainingSeconds != 300 {
		t.Fatalf("unexpected initial cache metadata: %+v", parsed.Cache)
	}

	// Verify OpenCode Go windows
	ocSummary := parsed.Summary.ByChannel["opencode-go"]
	if ocSummary == nil || ocSummary.Windows["monthly"] == nil || *ocSummary.Windows["monthly"].AvgRemainingPercent != 28 {
		t.Fatalf("unexpected opencode-go summary: %+v", ocSummary)
	}
	// Verify Codex primary window (94% used -> 6% remaining)
	codexSummary := parsed.Summary.ByChannel["codex"]
	if codexSummary == nil || codexSummary.MinRemainingPercent == nil || *codexSummary.MinRemainingPercent != 6 {
		t.Fatalf("unexpected codex summary: %+v", codexSummary)
	}
	// Verify Antigravity model groups
	agSummary := parsed.Summary.ByChannel["antigravity"]
	if agSummary == nil || agSummary.Windows["gemini_flash"] == nil || *agSummary.Windows["gemini_flash"].AvgRemainingPercent != 94 {
		t.Fatalf("unexpected antigravity summary: %+v", agSummary)
	}
	// Verify Kiro via dynamic QuotaProvider bridge
	kiroSummary := parsed.Summary.ByChannel["kiro"]
	if kiroSummary == nil || kiroSummary.MinRemainingPercent == nil || *kiroSummary.MinRemainingPercent != 84 {
		t.Fatalf("unexpected kiro summary: %+v", kiroSummary)
	}

	// Advance clock by 42s -> second call hits cache without extra upstream HTTP calls.
	clock = clock.Add(42 * time.Second)
	callsBefore := host.httpCalls.Load()
	resp2 := rt.handleManagement(managementRequest{
		Method:  http.MethodGet,
		Path:    fullMgmtPrefix + mgmtSummaryRoute,
		Headers: http.Header{"Authorization": {"Bearer mgmt-secret-key"}},
	})
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on cached summary, got %d", resp2.StatusCode)
	}
	if host.httpCalls.Load() != callsBefore {
		t.Fatalf("expected cached response to avoid upstream calls")
	}
	if resp2.Headers.Get("X-Quota-Cache") != "HIT" || resp2.Headers.Get("X-Quota-Cache-Age") != "42" || resp2.Headers.Get("X-Quota-Cache-TTL") != "300" {
		t.Fatalf("unexpected HIT cache headers: %v", resp2.Headers)
	}
	var cached quotaSnapshotResponse
	_ = json.Unmarshal(resp2.Body, &cached)
	if !cached.Cache.Hit || cached.Cache.AgeSeconds != 42 || cached.Cache.RemainingSeconds != 258 || len(cached.Accounts) != 0 {
		t.Fatalf("unexpected cached summary metadata: %+v accounts=%d", cached.Cache, len(cached.Accounts))
	}

	// Channel filter query (?channel=opencode-go) still uses cache.
	resp3 := rt.handleManagement(managementRequest{
		Method:  http.MethodGet,
		Path:    fullMgmtPrefix + mgmtQuotasRoute,
		Headers: http.Header{"Authorization": {"Bearer mgmt-secret-key"}},
		Query:   url.Values{"channel": {"opencode-go"}},
	})
	var filtered quotaSnapshotResponse
	_ = json.Unmarshal(resp3.Body, &filtered)
	if len(filtered.Accounts) != 1 || filtered.Accounts[0].Channel != "opencode-go" || !filtered.Cache.Hit {
		t.Fatalf("expected cached opencode-go account after filter, got %+v", filtered.Accounts)
	}

	// Advance clock past TTL (301s total) -> cache expires and triggers upstream refresh.
	clock = clock.Add(260 * time.Second)
	resp4 := rt.handleManagement(managementRequest{
		Method:  http.MethodGet,
		Path:    fullMgmtPrefix + mgmtSummaryRoute,
		Headers: http.Header{"Authorization": {"Bearer mgmt-secret-key"}},
	})
	if resp4.StatusCode != http.StatusOK || resp4.Headers.Get("X-Quota-Cache") != "MISS" {
		t.Fatalf("expected cache MISS after TTL expiry, got status=%d header=%s", resp4.StatusCode, resp4.Headers.Get("X-Quota-Cache"))
	}
	if host.httpCalls.Load() <= callsBefore {
		t.Fatalf("expected upstream HTTP calls to increase after cache expiry")
	}
}

func TestSingleflightConcurrentRefresh(t *testing.T) {
	gate := make(chan struct{})
	host := &fakeHostClient{
		entries: []hostAuthFileEntry{
			{AuthIndex: "idx-oc-1", Provider: "opencode-go", Name: "opencode.json", Status: "active"},
		},
		authJSON: map[string]json.RawMessage{
			"idx-oc-1": json.RawMessage(`{"api_key":"oc_test_key"}`),
		},
		httpFn: func(_ hostHTTPRequest) (hostHTTPResponse, error) {
			<-gate
			return hostHTTPResponse{
				StatusCode: 200,
				Body:       []byte(`{"usage":{"rolling":{"percent":10,"resetsAt":"2026-12-24T12:00:00Z"}}}`),
			}, nil
		},
	}

	rt := newPluginRuntime(host, nil)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp := rt.handleManagement(managementRequest{
				Method: http.MethodGet,
				Path:   fullMgmtPrefix + mgmtQuotasRoute,
			})
			if resp.StatusCode != http.StatusOK {
				t.Errorf("unexpected status %d", resp.StatusCode)
			}
		}()
	}
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()

	if calls := host.httpCalls.Load(); calls != 1 {
		t.Fatalf("expected singleflight to deduplicate to 1 upstream call, got %d", calls)
	}
}

func TestHostHTTPResponseUnmarshalBothCases(t *testing.T) {
	var pascal hostHTTPResponse
	if err := json.Unmarshal([]byte(`{"StatusCode":200,"Headers":{"Content-Type":["application/json"]},"Body":"e30="}`), &pascal); err != nil {
		t.Fatalf("unmarshal PascalCase failed: %v", err)
	}
	if pascal.StatusCode != 200 || string(pascal.Body) != "{}" {
		t.Fatalf("unexpected pascal decode: %+v", pascal)
	}

	var snake hostHTTPResponse
	if err := json.Unmarshal([]byte(`{"status_code":201,"headers":{"X-Test":["1"]},"body":"e30="}`), &snake); err != nil {
		t.Fatalf("unmarshal snake_case failed: %v", err)
	}
	if snake.StatusCode != 201 || string(snake.Body) != "{}" {
		t.Fatalf("unexpected snake decode: %+v", snake)
	}
}
