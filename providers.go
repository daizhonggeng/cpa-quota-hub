package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	codexQuotaURL         = "https://chatgpt.com/backend-api/wham/usage"
	geminiQuotaURL        = "https://cloudcode-pa.googleapis.com/v1internal:retrieveUserQuota"
	antigravityDailyURL   = "https://daily-cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels"
	antigravityProdURL    = "https://cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels"
	antigravitySandboxURL = "https://daily-cloudcode-pa.sandbox.googleapis.com/v1internal:fetchAvailableModels"
	claudeQuotaURL        = "https://api.anthropic.com/api/oauth/usage"
	kimiComQuotaURL       = "https://api.kimi.com/coding/v1/usages"
	kimiAIQuotaURL        = "https://api.kimi.ai/coding/v1/usages"
)

var builtInChannelList = []string{
	"codex",
	"antigravity",
	"opencode-go",
	"claude",
	"gemini-cli",
	"kimi",
	"xai",
}

type dynamicBridgeClient interface {
	listQuotaProviders(ctx context.Context, baseURL, mgmtKey string) (map[string]string, error)
	fetchPluginQuota(ctx context.Context, baseURL, mgmtKey, authIndex string) (cpaQuotaFetchResponse, error)
}

type httpDynamicBridge struct {
	client *http.Client
}

func newHTTPDynamicBridge() *httpDynamicBridge {
	return &httpDynamicBridge{
		client: &http.Client{
			Transport: &http.Transport{
				Proxy: nil, // Local loopback management calls must bypass outbound proxy-url.
			},
		},
	}
}

type cpaQuotaProvidersResponse struct {
	Providers []struct {
		PluginID           string   `json:"plugin_id"`
		Provider           string   `json:"provider"`
		DisplayName        string   `json:"display_name"`
		SupportedProviders []string `json:"supported_providers"`
	} `json:"providers"`
}

type cpaQuotaFetchResponse struct {
	Subscription *struct {
		Plan     string `json:"plan,omitempty"`
		TierName string `json:"tierName,omitempty"`
		TierID   string `json:"tierId,omitempty"`
	} `json:"subscription,omitempty"`
	Summary []quotaMetric `json:"summary,omitempty"`
	Groups  []struct {
		DisplayName string `json:"displayName,omitempty"`
		Buckets     []struct {
			Window            string  `json:"window,omitempty"`
			RemainingFraction float64 `json:"remainingFraction"`
			ResetTime         string  `json:"resetTime,omitempty"`
			Description       string  `json:"description,omitempty"`
		} `json:"buckets,omitempty"`
	} `json:"groups,omitempty"`
}

func (b *httpDynamicBridge) listQuotaProviders(ctx context.Context, baseURL, mgmtKey string) (map[string]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/v0/management/quota/providers", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+mgmtKey)
	req.Header.Set("Accept", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("quota providers HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var decoded cpaQuotaProvidersResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, err
	}
	providers := make(map[string]string, len(decoded.Providers))
	for _, p := range decoded.Providers {
		pid := strings.TrimSpace(p.PluginID)
		if key := strings.ToLower(strings.TrimSpace(p.Provider)); key != "" {
			providers[key] = pid
		}
		for _, sp := range p.SupportedProviders {
			if key := strings.ToLower(strings.TrimSpace(sp)); key != "" {
				providers[key] = pid
			}
		}
	}
	return providers, nil
}

func (b *httpDynamicBridge) fetchPluginQuota(ctx context.Context, baseURL, mgmtKey, authIndex string) (cpaQuotaFetchResponse, error) {
	payload, _ := json.Marshal(map[string]string{"auth_index": authIndex})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/v0/management/quota/fetch", bytes.NewReader(payload))
	if err != nil {
		return cpaQuotaFetchResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+mgmtKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return cpaQuotaFetchResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return cpaQuotaFetchResponse{}, upstreamError{Status: resp.StatusCode, Message: http.StatusText(resp.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return cpaQuotaFetchResponse{}, err
	}
	var decoded cpaQuotaFetchResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return cpaQuotaFetchResponse{}, fmt.Errorf("invalid quota provider response")
	}
	return decoded, nil
}

type scanContext struct {
	host             hostClient
	bridge           dynamicBridgeClient
	cfg              pluginConfig
	mgmtKey          string
	dynamicProviders map[string]string
}

func isNoiseCredential(entry hostAuthFileEntry) bool {
	if entry.RuntimeOnly {
		return true
	}
	if strings.TrimSpace(entry.AuthIndex) == "" {
		return true
	}
	prov := normalizedChannel(entry)
	nameLow := strings.ToLower(strings.TrimSpace(entry.Name))
	if prov == "" || prov == "unknown" {
		if strings.HasPrefix(nameLow, "plugin-state") || strings.HasSuffix(nameLow, "-state.json") || strings.HasSuffix(nameLow, "_state.json") {
			return true
		}
	}
	return false
}

func normalizedChannel(entry hostAuthFileEntry) string {
	raw := strings.ToLower(strings.TrimSpace(firstNonEmpty(entry.Provider, entry.Type)))
	switch raw {
	case "gemini", "gemini_cli", "geminicli":
		return "gemini-cli"
	case "opencode_go", "opencodego":
		return "opencode-go"
	case "kimi-ai", "kimi_ai", "kimi.ai":
		return "kimi-ai"
	case "x-ai", "grok":
		return "xai"
	default:
		return raw
	}
}

func credentialState(entry hostAuthFileEntry) string {
	if entry.Disabled {
		return "disabled"
	}
	if entry.Unavailable {
		return "unavailable"
	}
	if s := strings.TrimSpace(entry.Status); s != "" {
		return strings.ToLower(s)
	}
	return "active"
}

func sanitizedAccountLabel(entry hostAuthFileEntry, channel string, seq int, exposeIdentity bool) string {
	if lbl := strings.TrimSpace(entry.Label); lbl != "" && !looksLikeEmail(lbl) {
		return lbl
	}
	if exposeIdentity {
		if email := strings.TrimSpace(entry.Email); email != "" {
			return maskEmail(email)
		}
		if name := strings.TrimSpace(entry.Name); name != "" {
			return name
		}
	}
	if channel == "" {
		channel = "account"
	}
	return fmt.Sprintf("%s #%d", channel, seq)
}

func looksLikeEmail(s string) bool {
	return strings.Contains(s, "@") && strings.Contains(s, ".")
}

func maskEmail(email string) string {
	parts := strings.SplitN(email, "@", 2)
	if len(parts) != 2 {
		return "***"
	}
	local := parts[0]
	if len(local) <= 2 {
		return "**@" + parts[1]
	}
	return local[:2] + "***@" + parts[1]
}

func fetchAccountQuota(ctx context.Context, sc scanContext, entry hostAuthFileEntry, seq int) accountQuotaOut {
	channel := normalizedChannel(entry)
	base := accountQuotaOut{
		AuthIndex:       entry.AuthIndex,
		Channel:         channel,
		Label:           sanitizedAccountLabel(entry, channel, seq, sc.cfg.ExposeIdentity),
		CredentialState: credentialState(entry),
		Status:          "unsupported",
		Supported:       false,
	}
	if !entry.NextRetryAfter.IsZero() && entry.NextRetryAfter.After(time.Now().UTC()) {
		t := entry.NextRetryAfter.UTC()
		base.NextRetryAfter = &t
	}
	if entry.Disabled {
		base.Status = "disabled"
		return base
	}

	type builtInFetcher func(context.Context, hostClient, pluginConfig, hostAuthFileEntry, json.RawMessage, accountQuotaOut) accountQuotaOut
	fetchers := map[string]builtInFetcher{
		"codex":       fetchCodexQuota,
		"antigravity": fetchAntigravityQuota,
		"opencode-go": fetchOpenCodeGoQuota,
		"claude":      fetchClaudeQuota,
		"gemini-cli":  fetchGeminiCLIQuota,
		"kimi":        fetchKimiQuota,
		"kimi-ai":     fetchKimiQuota,
		"xai":         fetchXAIQuota,
	}

	if fetcher, ok := fetchers[channel]; ok {
		raw, err := sc.host.getAuth(ctx, entry.AuthIndex)
		if err != nil {
			// If direct auth read failed for a plugin-backed channel, try dynamic bridge before giving up.
			if sc.canUseDynamicBridge(channel) {
				return fetchViaDynamicBridge(ctx, sc, base)
			}
			base.Supported = true
			base.Status = "error"
			base.Error = &quotaErrorOut{Code: "auth_read_failed", Message: sanitizeErrorMessage(err.Error())}
			return base
		}
		res := fetcher(ctx, sc.host, sc.cfg, entry, raw, base)
		if res.Status == "error" && sc.canUseDynamicBridge(channel) {
			if fallback := fetchViaDynamicBridge(ctx, sc, base); fallback.Status != "error" {
				return fallback
			}
		}
		return res
	}

	if sc.canUseDynamicBridge(channel) {
		return fetchViaDynamicBridge(ctx, sc, base)
	}

	return base
}

func (sc scanContext) canUseDynamicBridge(channel string) bool {
	if !sc.cfg.EnableDynamicBridge || sc.bridge == nil || sc.mgmtKey == "" || sc.cfg.ManagementBaseURL == "" {
		return false
	}
	_, ok := sc.dynamicProviders[channel]
	return ok
}

func fetchViaDynamicBridge(ctx context.Context, sc scanContext, base accountQuotaOut) accountQuotaOut {
	base.Supported = true
	base.Source = "cpa_quota_provider"
	reqCtx, cancel := context.WithTimeout(ctx, sc.cfg.RequestTimeout)
	defer cancel()
	resp, err := sc.bridge.fetchPluginQuota(reqCtx, sc.cfg.ManagementBaseURL, sc.mgmtKey, base.AuthIndex)
	if err != nil {
		return withFetchError(base, err)
	}
	if resp.Subscription != nil {
		base.Plan = strings.TrimSpace(resp.Subscription.Plan)
		base.Tier = firstNonEmpty(resp.Subscription.TierName, resp.Subscription.TierID)
	}
	base.Metrics = append([]quotaMetric(nil), resp.Summary...)
	for _, g := range resp.Groups {
		for _, b := range g.Buckets {
			rem := clampPercent(b.RemainingFraction * 100)
			used := clampPercent(100 - rem)
			id := strings.ToLower(strings.TrimSpace(b.Window))
			if id == "" {
				id = strings.ToLower(strings.TrimSpace(g.DisplayName))
			}
			if id == "" {
				id = "default"
			}
			w := quotaWindow{
				ID:               id,
				Label:            firstNonEmpty(b.Window, g.DisplayName),
				RemainingPercent: floatPtr(rem),
				UsedPercent:      floatPtr(used),
				ResetAt:          timePtr(b.ResetTime),
				Description:      strings.TrimSpace(b.Description),
			}
			base.Windows = append(base.Windows, w)
		}
	}
	now := time.Now().UTC()
	base.FetchedAt = &now
	base.Status = statusFromWindowsAndMetrics(base.Windows, base.Metrics)
	return base
}

func fetchCodexQuota(ctx context.Context, host hostClient, cfg pluginConfig, entry hostAuthFileEntry, raw json.RawMessage, base accountQuotaOut) accountQuotaOut {
	base.Supported = true
	base.Source = "upstream"
	doc := parseDocument(raw)
	accessToken := lookupString(doc, "access_token")
	accountID := firstNonEmpty(
		lookupString(doc, "account_id"),
		lookupString(doc, "chatgpt_account_id"),
		entry.AccountID,
		accountIDFromJWT(lookupString(doc, "id_token")),
	)
	base.Plan = firstNonEmpty(lookupString(doc, "plan_type"), lookupString(doc, "chatgpt_plan_type"))
	if accessToken == "" || accountID == "" {
		base.Status = "error"
		base.Error = &quotaErrorOut{Code: "credential_incomplete", Message: "Codex access_token or account_id is missing"}
		return base
	}

	resp, err := doProviderRequest(ctx, host, cfg, hostHTTPRequest{
		Method: http.MethodGet,
		URL:    codexQuotaURL,
		Headers: map[string][]string{
			"Authorization":      {"Bearer " + accessToken},
			"Chatgpt-Account-Id": {accountID},
			"Accept":             {"application/json"},
			"User-Agent":         {"codex_cli_rs/0.76.0 (linux; arm64)"},
		},
	})
	if err != nil {
		return withFetchError(base, err)
	}

	var payload map[string]any
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		return withParseError(base, "invalid Codex quota response")
	}
	base.Plan = firstNonEmpty(stringValue(payload["plan_type"]), base.Plan)
	base.Windows = parseCodexWindows(payload)
	base.Credits = parseCodexCredits(payload)
	now := time.Now().UTC()
	base.FetchedAt = &now
	base.Status = statusFromWindows(base.Windows)
	return base
}

func fetchAntigravityQuota(ctx context.Context, host hostClient, cfg pluginConfig, entry hostAuthFileEntry, raw json.RawMessage, base accountQuotaOut) accountQuotaOut {
	base.Supported = true
	base.Source = "upstream"
	doc := parseDocument(raw)
	token := lookupString(doc, "access_token")
	projectID := firstNonEmpty(entry.ProjectID, lookupString(doc, "project_id"))
	base.Tier = firstNonEmpty(lookupString(doc, "paid_tier"), lookupString(doc, "current_tier"))
	if token == "" {
		base.Status = "error"
		base.Error = &quotaErrorOut{Code: "credential_incomplete", Message: "Antigravity access_token is missing"}
		return base
	}

	bodyMap := map[string]any{}
	if projectID != "" {
		bodyMap["project"] = projectID
	}
	bodyBytes, _ := json.Marshal(bodyMap)

	var lastErr error
	for _, endpoint := range []string{antigravityDailyURL, antigravityProdURL, antigravitySandboxURL} {
		resp, err := doProviderRequest(ctx, host, cfg, hostHTTPRequest{
			Method: http.MethodPost,
			URL:    endpoint,
			Body:   bodyBytes,
			Headers: map[string][]string{
				"Authorization": {"Bearer " + token},
				"Content-Type":  {"application/json"},
				"Accept":        {"application/json"},
				"User-Agent":    {"antigravity/1.21.9 linux/arm64"},
			},
		})
		if err != nil {
			lastErr = err
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(resp.Body, &payload); err != nil {
			lastErr = fmt.Errorf("invalid Antigravity quota response")
			continue
		}
		models := parseAntigravityModels(payload)
		base.Windows = aggregateAntigravityModelGroups(models)
		if cfg.IncludeModels {
			base.Models = models
		}
		now := time.Now().UTC()
		base.FetchedAt = &now
		base.Status = statusFromModels(models)
		return base
	}
	return withFetchError(base, lastErr)
}

func fetchOpenCodeGoQuota(ctx context.Context, host hostClient, cfg pluginConfig, entry hostAuthFileEntry, raw json.RawMessage, base accountQuotaOut) accountQuotaOut {
	base.Supported = true
	base.Source = "upstream"
	doc := parseDocument(raw)
	apiKey := firstNonEmpty(lookupString(doc, "api_key"), lookupString(doc, "apiKey"), lookupString(doc, "access_token"))
	if apiKey == "" {
		base.Status = "error"
		base.Error = &quotaErrorOut{Code: "credential_incomplete", Message: "OpenCode Go api_key is missing"}
		return base
	}

	baseURL := cfg.OpenCodeGoBaseURL
	if customBase := firstNonEmpty(entry.BaseURL, lookupString(doc, "base_url")); customBase != "" {
		if validated, err := validateHTTPURL("base_url", customBase, false); err == nil {
			baseURL = strings.TrimRight(validated, "/")
		}
	}

	resp, err := doProviderRequest(ctx, host, cfg, hostHTTPRequest{
		Method: http.MethodGet,
		URL:    strings.TrimRight(baseURL, "/") + "/usage",
		Headers: map[string][]string{
			"Authorization": {"Bearer " + apiKey},
			"Accept":        {"application/json"},
		},
	})
	if err != nil {
		return withFetchError(base, err)
	}

	var decoded struct {
		Plan  string `json:"plan"`
		Usage map[string]struct {
			Percent  *float64 `json:"percent"`
			ResetsAt string   `json:"resetsAt"`
			ResetAt  string   `json:"reset_at"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(resp.Body, &decoded); err != nil {
		return withParseError(base, "invalid OpenCode Go usage response")
	}

	base.Plan = firstNonEmpty(decoded.Plan, "Go")
	order := []struct {
		id    string
		label string
	}{
		{"rolling", "Rolling"},
		{"weekly", "Weekly"},
		{"monthly", "Monthly"},
	}
	seen := make(map[string]bool, len(order))
	for _, item := range order {
		w, ok := decoded.Usage[item.id]
		if !ok || w.Percent == nil || math.IsNaN(*w.Percent) || math.IsInf(*w.Percent, 0) {
			continue
		}
		seen[item.id] = true
		used := clampPercent(*w.Percent)
		rem := clampPercent(100 - used)
		base.Windows = append(base.Windows, quotaWindow{
			ID:               item.id,
			Label:            item.label,
			UsedPercent:      floatPtr(used),
			RemainingPercent: floatPtr(rem),
			ResetAt:          timePtr(firstNonEmpty(w.ResetsAt, w.ResetAt)),
		})
	}
	// Preserve any extra usage windows returned by future OpenCode Go plans in deterministic order.
	var extraKeys []string
	for k := range decoded.Usage {
		if !seen[k] {
			extraKeys = append(extraKeys, k)
		}
	}
	sort.Strings(extraKeys)
	for _, k := range extraKeys {
		w := decoded.Usage[k]
		if w.Percent == nil || math.IsNaN(*w.Percent) || math.IsInf(*w.Percent, 0) {
			continue
		}
		used := clampPercent(*w.Percent)
		rem := clampPercent(100 - used)
		base.Windows = append(base.Windows, quotaWindow{
			ID:               strings.ToLower(k),
			Label:            k,
			UsedPercent:      floatPtr(used),
			RemainingPercent: floatPtr(rem),
			ResetAt:          timePtr(firstNonEmpty(w.ResetsAt, w.ResetAt)),
		})
	}

	now := time.Now().UTC()
	base.FetchedAt = &now
	base.Status = statusFromWindows(base.Windows)
	return base
}

func fetchClaudeQuota(ctx context.Context, host hostClient, cfg pluginConfig, _ hostAuthFileEntry, raw json.RawMessage, base accountQuotaOut) accountQuotaOut {
	base.Supported = true
	base.Source = "upstream"
	doc := parseDocument(raw)
	token := lookupString(doc, "access_token")
	if token == "" {
		base.Status = "error"
		base.Error = &quotaErrorOut{Code: "credential_incomplete", Message: "Claude access_token is missing"}
		return base
	}

	resp, err := doProviderRequest(ctx, host, cfg, hostHTTPRequest{
		Method: http.MethodGet,
		URL:    claudeQuotaURL,
		Headers: map[string][]string{
			"Authorization":  {"Bearer " + token},
			"Accept":         {"application/json"},
			"anthropic-beta": {"oauth-2025-04-20"},
			"User-Agent":     {"claude-code/2.1.0"},
		},
	})
	if err != nil {
		return withFetchError(base, err)
	}

	var payload map[string]any
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		return withParseError(base, "invalid Claude quota response")
	}

	windowDefs := []struct {
		id    string
		key   string
		label string
	}{
		{"five_hour", "five_hour", "5-Hour"},
		{"seven_day", "seven_day", "7-Day"},
		{"seven_day_opus", "seven_day_opus", "7-Day Opus"},
		{"seven_day_sonnet", "seven_day_sonnet", "7-Day Sonnet"},
	}
	for _, wd := range windowDefs {
		w, _ := payload[wd.key].(map[string]any)
		if w == nil {
			continue
		}
		used := numberPtr(w["utilization"])
		if used == nil {
			continue
		}
		u := clampPercent(*used)
		r := clampPercent(100 - u)
		base.Windows = append(base.Windows, quotaWindow{
			ID:               wd.id,
			Label:            wd.label,
			UsedPercent:      floatPtr(u),
			RemainingPercent: floatPtr(r),
			ResetAt:          timePtr(firstValueAny(w["resets_at"], w["reset_at"])),
		})
	}
	if extra, ok := payload["extra_usage"].(map[string]any); ok {
		if usedCredits := numberPtr(extra["used_credits"]); usedCredits != nil {
			base.Metrics = append(base.Metrics, quotaMetric{
				Key:      "extra_usage_used",
				Label:    "Extra Usage Used",
				Value:    *usedCredits / 100.0,
				Format:   "currency",
				Currency: "USD",
			})
		}
		if monthlyLimit := numberPtr(extra["monthly_limit"]); monthlyLimit != nil {
			base.Metrics = append(base.Metrics, quotaMetric{
				Key:      "extra_usage_limit",
				Label:    "Extra Usage Limit",
				Value:    *monthlyLimit / 100.0,
				Format:   "currency",
				Currency: "USD",
			})
		}
	}

	now := time.Now().UTC()
	base.FetchedAt = &now
	base.Status = statusFromWindowsAndMetrics(base.Windows, base.Metrics)
	return base
}

func fetchGeminiCLIQuota(ctx context.Context, host hostClient, cfg pluginConfig, entry hostAuthFileEntry, raw json.RawMessage, base accountQuotaOut) accountQuotaOut {
	base.Supported = true
	base.Source = "upstream"
	doc := parseDocument(raw)
	token := lookupString(doc, "access_token")
	projectID := firstNonEmpty(entry.ProjectID, lookupString(doc, "project_id"))
	if token == "" || projectID == "" {
		base.Status = "error"
		base.Error = &quotaErrorOut{Code: "credential_incomplete", Message: "Gemini CLI access_token or project_id is missing"}
		return base
	}

	bodyBytes, _ := json.Marshal(map[string]any{"project": projectID})
	metadataJSON, _ := json.Marshal(map[string]string{
		"ideType":    "IDE_UNSPECIFIED",
		"platform":   "PLATFORM_UNSPECIFIED",
		"pluginType": "GEMINI",
	})
	resp, err := doProviderRequest(ctx, host, cfg, hostHTTPRequest{
		Method: http.MethodPost,
		URL:    geminiQuotaURL,
		Body:   bodyBytes,
		Headers: map[string][]string{
			"Authorization":     {"Bearer " + token},
			"Content-Type":      {"application/json"},
			"Accept":            {"application/json"},
			"User-Agent":        {"google-api-nodejs-client/9.15.1"},
			"X-Goog-Api-Client": {"google-cloud-sdk vscode_cloudshelleditor/0.1"},
			"Client-Metadata":   {string(metadataJSON)},
		},
	})
	if err != nil {
		return withFetchError(base, err)
	}

	var payload map[string]any
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		return withParseError(base, "invalid Gemini CLI quota response")
	}
	base.Windows = parseGeminiBuckets(payload)
	now := time.Now().UTC()
	base.FetchedAt = &now
	base.Status = statusFromWindows(base.Windows)
	return base
}

func fetchKimiQuota(ctx context.Context, host hostClient, cfg pluginConfig, entry hostAuthFileEntry, raw json.RawMessage, base accountQuotaOut) accountQuotaOut {
	base.Supported = true
	base.Source = "upstream"
	doc := parseDocument(raw)
	token := lookupString(doc, "access_token")
	if token == "" {
		base.Status = "error"
		base.Error = &quotaErrorOut{Code: "credential_incomplete", Message: "Kimi access_token is missing"}
		return base
	}

	usageURL := kimiComQuotaURL
	if base.Channel == "kimi-ai" || strings.Contains(strings.ToLower(entry.BaseURL), "kimi.ai") || strings.EqualFold(lookupString(doc, "domain"), "ai") {
		usageURL = kimiAIQuotaURL
	}
	resp, err := doProviderRequest(ctx, host, cfg, hostHTTPRequest{
		Method: http.MethodGet,
		URL:    usageURL,
		Headers: map[string][]string{
			"Authorization": {"Bearer " + token},
			"Accept":        {"application/json"},
		},
	})
	if err != nil {
		return withFetchError(base, err)
	}
	var payload map[string]any
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		return withParseError(base, "invalid Kimi usage response")
	}
	base.Windows = parseKimiWindows(payload)
	now := time.Now().UTC()
	base.FetchedAt = &now
	base.Status = statusFromWindows(base.Windows)
	return base
}

func doProviderRequest(ctx context.Context, host hostClient, cfg pluginConfig, req hostHTTPRequest) (hostHTTPResponse, error) {
	reqCtx, cancel := context.WithTimeout(ctx, cfg.RequestTimeout)
	defer cancel()
	resp, err := host.doHTTP(reqCtx, req)
	if err != nil {
		return hostHTTPResponse{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return hostHTTPResponse{}, upstreamError{Status: resp.StatusCode, Message: http.StatusText(resp.StatusCode)}
	}
	return resp, nil
}

type upstreamError struct {
	Status  int
	Message string
}

func (e upstreamError) Error() string {
	return fmt.Sprintf("upstream HTTP %d: %s", e.Status, e.Message)
}

func withFetchError(base accountQuotaOut, err error) accountQuotaOut {
	base.Status = "error"
	if err == nil {
		err = fmt.Errorf("quota fetch failed")
	}
	qe := &quotaErrorOut{
		Code:    "quota_fetch_failed",
		Message: sanitizeErrorMessage(err.Error()),
	}
	if uerr, ok := err.(upstreamError); ok {
		qe.UpstreamStatus = uerr.Status
	}
	base.Error = qe
	return base
}

func withParseError(base accountQuotaOut, msg string) accountQuotaOut {
	base.Status = "error"
	base.Error = &quotaErrorOut{
		Code:    "invalid_upstream_response",
		Message: msg,
	}
	return base
}

func sanitizeErrorMessage(msg string) string {
	msg = strings.TrimSpace(msg)
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return msg
}

// Parsing helpers

func parseCodexWindows(payload map[string]any) []quotaWindow {
	var out []quotaWindow
	if rate, _ := payload["rate_limit"].(map[string]any); rate != nil {
		for _, item := range []struct{ id, key, label string }{
			{"primary", "primary_window", "Primary"},
			{"secondary", "secondary_window", "Secondary"},
		} {
			if w, _ := rate[item.key].(map[string]any); w != nil {
				out = append(out, parsePercentWindow(item.id, item.label, w))
			}
		}
	}
	if review, _ := payload["code_review_rate_limit"].(map[string]any); review != nil {
		for _, item := range []struct{ id, key, label string }{
			{"code_review_primary", "primary_window", "Code Review Primary"},
			{"code_review_secondary", "secondary_window", "Code Review Secondary"},
		} {
			if w, _ := review[item.key].(map[string]any); w != nil {
				out = append(out, parsePercentWindow(item.id, item.label, w))
			}
		}
	}
	if additional, _ := payload["additional_rate_limits"].([]any); len(additional) > 0 {
		for idx, rawItem := range additional {
			item, _ := rawItem.(map[string]any)
			if item == nil {
				continue
			}
			nested, _ := item["rate_limit"].(map[string]any)
			if nested == nil {
				continue
			}
			limitName := firstNonEmpty(stringValue(item["limit_name"]), fmt.Sprintf("additional_%d", idx+1))
			slug := slugifyWindowID(limitName)
			if w, _ := nested["primary_window"].(map[string]any); w != nil {
				out = append(out, parsePercentWindow(slug+"_primary", limitName+" Primary", w))
			}
			if w, _ := nested["secondary_window"].(map[string]any); w != nil {
				out = append(out, parsePercentWindow(slug+"_secondary", limitName+" Secondary", w))
			}
		}
	}
	return out
}

func parseCodexCredits(payload map[string]any) *creditsInfo {
	raw, _ := payload["credits"].(map[string]any)
	if raw == nil {
		return nil
	}
	info := &creditsInfo{
		HasCredits:      boolValue(raw["has_credits"]),
		Unlimited:       boolValue(raw["unlimited"]),
		OverageLimitHit: boolValue(raw["overage_limit_reached"]),
	}
	if bal := stringValue(raw["balance"]); bal != "" {
		info.Balance = bal
	} else if num := numberPtr(raw["balance"]); num != nil {
		info.Balance = strconv.FormatFloat(*num, 'f', -1, 64)
	}
	return info
}

func parsePercentWindow(id, label string, value map[string]any) quotaWindow {
	used := numberPtr(value["used_percent"])
	var usedPtr, remPtr *float64
	if used != nil {
		u := clampPercent(*used)
		r := clampPercent(100 - u)
		usedPtr = &u
		remPtr = &r
	}
	return quotaWindow{
		ID:               id,
		Label:            label,
		UsedPercent:      usedPtr,
		RemainingPercent: remPtr,
		ResetAt:          unixTimePtr(value["reset_at"]),
		WindowSeconds:    int64Value(value["limit_window_seconds"]),
	}
}

func parseGeminiBuckets(payload map[string]any) []quotaWindow {
	buckets, _ := payload["buckets"].([]any)
	out := make([]quotaWindow, 0, len(buckets))
	for _, raw := range buckets {
		b, _ := raw.(map[string]any)
		if b == nil {
			continue
		}
		id := firstNonEmpty(stringValue(b["modelId"]), stringValue(b["model_id"]))
		if id == "" {
			continue
		}
		remFrac := numberPtr(firstValueAny(b["remainingFraction"], b["remaining_fraction"]))
		var remPtr, usedPtr *float64
		if remFrac != nil {
			r := clampPercent(*remFrac * 100)
			u := clampPercent(100 - r)
			remPtr = &r
			usedPtr = &u
		}
		out = append(out, quotaWindow{
			ID:               id,
			Label:            id,
			RemainingPercent: remPtr,
			UsedPercent:      usedPtr,
			ResetAt:          timePtr(firstValueAny(b["resetTime"], b["reset_time"])),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func parseAntigravityModels(payload map[string]any) []modelQuota {
	models, _ := payload["models"].(map[string]any)
	out := make([]modelQuota, 0, len(models))
	for id, raw := range models {
		entry, _ := raw.(map[string]any)
		if entry == nil {
			continue
		}
		quota, _ := firstValueAny(entry["quotaInfo"], entry["quota_info"]).(map[string]any)
		if quota == nil {
			continue
		}
		remFrac := numberPtr(firstValueAny(quota["remainingFraction"], quota["remaining_fraction"]))
		var remPtr, usedPtr *float64
		if remFrac != nil {
			r := clampPercent(*remFrac * 100)
			u := clampPercent(100 - r)
			remPtr = &r
			usedPtr = &u
		}
		out = append(out, modelQuota{
			Model:            id,
			Group:            classifyAntigravityGroup(id),
			RemainingPercent: remPtr,
			UsedPercent:      usedPtr,
			ResetAt:          timePtr(firstValueAny(quota["resetTime"], quota["reset_time"])),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out
}

func classifyAntigravityGroup(modelID string) string {
	low := strings.ToLower(modelID)
	switch {
	case strings.Contains(low, "claude"):
		return "claude"
	case strings.Contains(low, "flash"):
		return "gemini_flash"
	case strings.Contains(low, "gemini") && (strings.Contains(low, "pro") || strings.Contains(low, "ultra") || strings.Contains(low, "high")):
		return "gemini_pro"
	case strings.Contains(low, "gemini"):
		return "gemini"
	case strings.Contains(low, "gpt"):
		return "gpt"
	default:
		return "other"
	}
}

func aggregateAntigravityModelGroups(models []modelQuota) []quotaWindow {
	type agg struct {
		minRem   float64
		hasRem   bool
		earliest *time.Time
		count    int
	}
	groups := make(map[string]*agg)
	for _, m := range models {
		g := m.Group
		if g == "" {
			g = "other"
		}
		a := groups[g]
		if a == nil {
			a = &agg{}
			groups[g] = a
		}
		a.count++
		if m.RemainingPercent != nil {
			if !a.hasRem || *m.RemainingPercent < a.minRem {
				a.minRem = *m.RemainingPercent
				a.hasRem = true
			}
		}
		if m.ResetAt != nil {
			if a.earliest == nil || m.ResetAt.Before(*a.earliest) {
				t := *m.ResetAt
				a.earliest = &t
			}
		}
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]quotaWindow, 0, len(keys))
	for _, k := range keys {
		a := groups[k]
		w := quotaWindow{
			ID:          k,
			Label:       k,
			ResetAt:     a.earliest,
			Description: fmt.Sprintf("%d models (minimum remaining)", a.count),
		}
		if a.hasRem {
			r := round2(a.minRem)
			u := round2(clampPercent(100 - r))
			w.RemainingPercent = &r
			w.UsedPercent = &u
		}
		out = append(out, w)
	}
	return out
}

func parseKimiWindows(payload map[string]any) []quotaWindow {
	var out []quotaWindow
	extractLimit := func(id, label string, m map[string]any) {
		if m == nil {
			return
		}
		limit := numberPtr(firstValueAny(m["limit"], m["total"]))
		remaining := numberPtr(m["remaining"])
		used := numberPtr(m["used"])
		var remPtr, usedPtr *float64
		if limit != nil && *limit > 0 {
			if remaining != nil {
				r := clampPercent((*remaining / *limit) * 100)
				u := clampPercent(100 - r)
				remPtr, usedPtr = &r, &u
			} else if used != nil {
				u := clampPercent((*used / *limit) * 100)
				r := clampPercent(100 - u)
				remPtr, usedPtr = &r, &u
			}
		}
		if remPtr == nil {
			return
		}
		out = append(out, quotaWindow{
			ID:               id,
			Label:            label,
			RemainingPercent: remPtr,
			UsedPercent:      usedPtr,
			ResetAt:          timePtr(firstValueAny(m["resetTime"], m["reset_time"], m["resetAt"], m["reset_at"])),
		})
	}
	if usage, _ := payload["usage"].(map[string]any); usage != nil {
		extractLimit("usage", "Usage", usage)
	}
	if limits, _ := payload["limits"].([]any); len(limits) > 0 {
		for idx, item := range limits {
			lm, _ := item.(map[string]any)
			if lm == nil {
				continue
			}
			detail, _ := lm["detail"].(map[string]any)
			if detail == nil {
				detail = lm
			}
			winName := fmt.Sprintf("limit_%d", idx+1)
			if win, _ := lm["window"].(map[string]any); win != nil {
				dur := int64Value(win["duration"])
				unit := stringValue(win["timeUnit"])
				if dur > 0 && unit != "" {
					winName = slugifyWindowID(fmt.Sprintf("%d_%s", dur, unit))
				}
			}
			extractLimit(winName, winName, detail)
		}
	}
	return out
}

// Generic value helpers

func statusFromWindows(windows []quotaWindow) string {
	if len(windows) == 0 {
		return "unknown"
	}
	observed := false
	for _, w := range windows {
		if w.RemainingPercent != nil {
			observed = true
			if *w.RemainingPercent > 0 {
				return "available"
			}
		}
	}
	if observed {
		return "exhausted"
	}
	return "unknown"
}

func statusFromWindowsAndMetrics(windows []quotaWindow, metrics []quotaMetric) string {
	st := statusFromWindows(windows)
	if st != "unknown" {
		return st
	}
	if len(metrics) > 0 {
		return "available"
	}
	return "unknown"
}

func statusFromModels(models []modelQuota) string {
	if len(models) == 0 {
		return "unknown"
	}
	observed := false
	for _, m := range models {
		if m.RemainingPercent != nil {
			observed = true
			if *m.RemainingPercent > 0 {
				return "available"
			}
		}
	}
	if observed {
		return "exhausted"
	}
	return "unknown"
}

func parseDocument(raw json.RawMessage) map[string]any {
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	return doc
}

func lookupString(value any, key string) string {
	if m, ok := value.(map[string]any); ok {
		if v := stringValue(m[key]); v != "" {
			return v
		}
		for _, child := range m {
			if v := lookupString(child, key); v != "" {
				return v
			}
		}
	}
	if a, ok := value.([]any); ok {
		for _, child := range a {
			if v := lookupString(child, key); v != "" {
				return v
			}
		}
	}
	return ""
}

func stringValue(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func boolValue(v any) bool {
	b, _ := v.(bool)
	return b
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func firstValueAny(values ...any) any {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}

func numberPtr(v any) *float64 {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return nil
		}
		return &n
	case json.Number:
		f, err := n.Float64()
		if err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return &f
		}
	case int:
		f := float64(n)
		return &f
	case int64:
		f := float64(n)
		return &f
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		if err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return &f
		}
	}
	return nil
}

func int64Value(v any) int64 {
	if n := numberPtr(v); n != nil {
		return int64(*n)
	}
	return 0
}

func clampPercent(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return round2(math.Max(0, math.Min(100, v)))
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func floatPtr(v float64) *float64 {
	return &v
}

func unixTimePtr(v any) *time.Time {
	n := int64Value(v)
	if n <= 0 {
		return nil
	}
	if n > 1e12 {
		n /= 1000
	}
	t := time.Unix(n, 0).UTC()
	return &t
}

func timePtr(v any) *time.Time {
	if n := int64Value(v); n > 1e9 {
		return unixTimePtr(n)
	}
	s := stringValue(v)
	if s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t, err = time.Parse(time.RFC3339, s)
		if err != nil {
			return nil
		}
	}
	u := t.UTC()
	return &u
}

func accountIDFromJWT(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var doc map[string]any
	if json.Unmarshal(payload, &doc) != nil {
		return ""
	}
	if v := stringValue(doc["chatgpt_account_id"]); v != "" {
		return v
	}
	if auth, ok := doc["https://api.openai.com/auth"].(map[string]any); ok {
		return stringValue(auth["chatgpt_account_id"])
	}
	return ""
}

func slugifyWindowID(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastUnderscore := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastUnderscore = false
		} else if !lastUnderscore && b.Len() > 0 {
			b.WriteByte('_')
			lastUnderscore = true
		}
	}
	return strings.Trim(b.String(), "_")
}
