package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func countPtr(n int64) *int64 {
	return &n
}

func statsRequest() managementRequest {
	return managementRequest{
		Method: http.MethodGet,
		Path:   fullMgmtPrefix + mgmtQuotasRoute,
		Query:  url.Values{"include_requests": {"true"}},
	}
}

// Decode the actual management payload independently of the implementation types.
type statsResponse struct {
	FetchedAt time.Time `json:"fetched_at"`
	Accounts  []struct {
		Index string `json:"auth_index"`
		Stats *struct {
			FetchedAt time.Time `json:"fetched_at"`
			Success   int64     `json:"success"`
			Failed    int64     `json:"failed"`
			Recent    []struct {
				Time    string `json:"time"`
				Success int64  `json:"success"`
				Failed  int64  `json:"failed"`
			} `json:"recent_requests"`
		} `json:"request_stats"`
	} `json:"accounts"`
}

func readStats(t *testing.T, resp managementResponse) statsResponse {
	t.Helper()
	var result statsResponse
	if resp.StatusCode != http.StatusOK || json.Unmarshal(resp.Body, &result) != nil || len(result.Accounts) != 1 {
		t.Fatalf("unexpected quota response %d: %s", resp.StatusCode, resp.Body)
	}
	return result
}

func TestRequestStatsHostPayloadAndFilters(t *testing.T) {
	const input = `{"files":[
  {"auth_index":"a","provider":"codex","email":"hidden@example.test","success":19,"failed":3,
   "recent_requests":[{"time":"23:50-00:00","success":0,"failed":0},{"time":"00:00-00:10","success":2,"failed":1,"note":"hidden-note"}]},
  {"auth_index":"b","provider":"codex","disabled":true,"failed":7},
  {"auth_index":"c","provider":"kimi","success":5},
  {"auth_index":"d","provider":"codex","runtime_only":true,"success":9}
 ]}`
	var auth hostAuthListResponse
	if err := json.Unmarshal([]byte(input), &auth); err != nil {
		t.Fatal(err)
	}
	host := &fakeHostClient{entries: auth.Files}
	rt := newPluginRuntime(host, nil)
	req := statsRequest()
	req.Query.Set("channel", "codex")
	resp := rt.handleManagement(req)
	result := readStats(t, resp)
	stats := result.Accounts[0].Stats
	if result.Accounts[0].Index != "a" || stats == nil || stats.Success != 19 || stats.Failed != 3 || stats.FetchedAt.IsZero() {
		t.Fatalf("missing host stats: %s", resp.Body)
	}
	if len(stats.Recent) != 2 || stats.Recent[0].Time != "23:50-00:00" || stats.Recent[1].Success != 2 || stats.Recent[1].Failed != 1 {
		t.Fatalf("bucket order or counts changed: %+v", stats.Recent)
	}
	body := string(resp.Body)
	if strings.Contains(body, "hidden") || !strings.Contains(body, `"success":0,"failed":0`) {
		t.Fatalf("unexpected bucket fields: %s", body)
	}
	req.Query.Set("include_disabled", "true")
	req.Method, req.Path = http.MethodPost, fullMgmtPrefix+mgmtRefreshRoute
	var all statsResponse
	resp = rt.handleManagement(req)
	if err := json.Unmarshal(resp.Body, &all); err != nil || len(all.Accounts) != 2 {
		t.Fatalf("disabled account missing: %s", resp.Body)
	}
	disabled := all.Accounts[1].Stats
	if disabled == nil || disabled.Failed != 7 || disabled.Recent != nil {
		t.Fatalf("counter-only host: %s", resp.Body)
	}
}

func TestRequestStatsPreserveZeroCounters(t *testing.T) {
	const input = `{"files":[{"auth_index":"idle","provider":"custom","success":0,"failed":0}]}`
	var auth hostAuthListResponse
	if err := json.Unmarshal([]byte(input), &auth); err != nil {
		t.Fatal(err)
	}
	rt := newPluginRuntime(&fakeHostClient{entries: auth.Files}, nil)
	resp := rt.handleManagement(statsRequest())
	stats := readStats(t, resp).Accounts[0].Stats
	if stats == nil || stats.Success != 0 || stats.Failed != 0 || stats.Recent != nil {
		t.Fatalf("expected explicit zero counters without history: %s", resp.Body)
	}
}

func TestRequestStatsRefreshWithoutQuotaScan(t *testing.T) {
	host := &fakeHostClient{
		entries:  []hostAuthFileEntry{{AuthIndex: "one", Provider: "opencode-go", Success: countPtr(12)}},
		authJSON: map[string]json.RawMessage{"one": json.RawMessage(`{"api_key":"fixture"}`)},
		httpFn: func(hostHTTPRequest) (hostHTTPResponse, error) {
			return hostHTTPResponse{StatusCode: 200, Body: []byte(`{"usage":{"rolling":{"percent":10}}}`)}, nil
		},
	}
	rt := newPluginRuntime(host, nil)
	now := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	rt.nowFn = func() time.Time { return now }
	req := statsRequest()
	initial := readStats(t, rt.handleManagement(req))
	host.entries[0].Success = countPtr(15)
	now = now.Add(29 * time.Second)
	cached := readStats(t, rt.handleManagement(req))
	if stats := cached.Accounts[0].Stats; stats == nil || stats.Success != 12 || host.listCalls.Load() != 1 {
		t.Fatal("expected to reuse initial host sample for 30s")
	}
	now = now.Add(time.Second)
	const clients = 8
	responses := make(chan managementResponse, clients)
	for range clients {
		go func() { responses <- rt.handleManagement(req) }()
	}
	for range clients {
		resp := <-responses
		updated := readStats(t, resp)
		stats := updated.Accounts[0].Stats
		if stats == nil || stats.Success != 15 || !stats.FetchedAt.Equal(now) {
			t.Errorf("wrong stats: %s", resp.Body)
		}
		if resp.Headers.Get("X-Quota-Cache") != "HIT" || !updated.FetchedAt.Equal(initial.FetchedAt) {
			t.Error("stats changed quota freshness")
		}
	}
	if host.listCalls.Load() != 2 || host.httpCalls.Load() != 1 || host.getCalls["one"] != 1 {
		t.Fatal("expected one extra auth list and no quota or credential fetch")
	}
	req.Query = nil
	if readStats(t, rt.handleManagement(req)).Accounts[0].Stats != nil {
		t.Fatal("request stats leaked into the shared quota snapshot")
	}
}

func TestRequestStatsRequireSecondaryToken(t *testing.T) {
	host := &fakeHostClient{}
	rt := newPluginRuntime(host, nil)
	cfg, err := parsePluginConfigYAML("api-tokens: [stats-test-token]")
	if err != nil {
		t.Fatal(err)
	}
	rt.applyConfig(cfg)
	if resp := rt.handleManagement(statsRequest()); resp.StatusCode != http.StatusUnauthorized || host.listCalls.Load() != 0 {
		t.Fatal("expected secondary authentication before reading host stats")
	}
}

func TestRequestStatsOptInAndMissingData(t *testing.T) {
	host := &fakeHostClient{entries: []hostAuthFileEntry{{AuthIndex: "one", Provider: "custom", Success: countPtr(10)}}}
	rt := newPluginRuntime(host, nil)
	now := time.Now().UTC()
	rt.nowFn = func() time.Time { return now }
	req := statsRequest()
	req.Query = nil
	if readStats(t, rt.handleManagement(req)).Accounts[0].Stats != nil {
		t.Fatal("default response includes request stats")
	}
	now = now.Add(time.Minute)
	req = statsRequest()
	req.Path = fullMgmtPrefix + mgmtSummaryRoute
	if resp := rt.handleManagement(req); strings.Contains(string(resp.Body), "request_stats") || host.listCalls.Load() != 1 {
		t.Fatal("summary read request stats")
	}
	host.entries = []hostAuthFileEntry{{AuthIndex: "other", Provider: "custom", Success: countPtr(20)}}
	if readStats(t, rt.handleManagement(statsRequest())).Accounts[0].Stats != nil {
		t.Fatal("counter assigned to a removed credential")
	}
	now = now.Add(time.Minute)
	host.entries = []hostAuthFileEntry{{AuthIndex: "one", Provider: "custom"}}
	if readStats(t, rt.handleManagement(statsRequest())).Accounts[0].Stats != nil {
		t.Fatal("invented data for a legacy host")
	}
}

type failingStatsHost struct{ *fakeHostClient }

func (f failingStatsHost) listAuth(ctx context.Context) ([]hostAuthFileEntry, error) {
	if f.listCalls.Load() != 0 {
		return nil, errors.New("host list failed")
	}
	return f.fakeHostClient.listAuth(ctx)
}

func TestRequestStatsFailurePreservesQuota(t *testing.T) {
	host := failingStatsHost{&fakeHostClient{entries: []hostAuthFileEntry{{AuthIndex: "one", Provider: "custom", Failed: countPtr(1)}}}}
	rt := newPluginRuntime(host, nil)
	now := time.Now().UTC()
	rt.nowFn = func() time.Time { return now }
	first := readStats(t, rt.handleManagement(statsRequest()))
	now = now.Add(time.Minute)
	next := readStats(t, rt.handleManagement(statsRequest()))
	if first.Accounts[0].Stats == nil || next.Accounts[0].Stats != nil || !first.FetchedAt.Equal(next.FetchedAt) {
		t.Fatal("expected cached quota without fabricated or stale stats")
	}
}
