package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

type cachedSnapshot struct {
	fetchedAt      time.Time
	expiresAt      time.Time
	accounts       []accountQuotaOut
	skippedRecords int
	disabledCount  int
}

type inFlightScan struct {
	done chan struct{}
	snap cachedSnapshot
	err  error
}

type pluginRuntime struct {
	mu           sync.RWMutex
	cfg          pluginConfig
	host         hostClient
	bridge       dynamicBridgeClient
	cache        *cachedSnapshot
	lastRefresh  time.Time
	inFlight     *inFlightScan
	nowFn        func() time.Time
}

var activeRuntime = newPluginRuntime(cgoHostClient{}, newHTTPDynamicBridge())

func newPluginRuntime(host hostClient, bridge dynamicBridgeClient) *pluginRuntime {
	return &pluginRuntime{
		cfg:    defaultPluginConfig(),
		host:   host,
		bridge: bridge,
		nowFn:  func() time.Time { return time.Now().UTC() },
	}
}

func (r *pluginRuntime) applyConfig(cfg pluginConfig) {
	r.mu.Lock()
	r.cfg = cfg
	r.cache = nil
	r.mu.Unlock()
}

func (r *pluginRuntime) shutdown() {
	r.mu.Lock()
	r.cache = nil
	r.inFlight = nil
	r.mu.Unlock()
}

func (r *pluginRuntime) handleManagement(req managementRequest) managementResponse {
	path := strings.TrimRight(strings.TrimSpace(req.Path), "/")
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}

	// Browser panel HTML resource (unauthenticated GET; JS authenticates API calls).
	if path == fullResourcePrefix+resPanelPath {
		if method != http.MethodGet {
			return jsonErrorResponse(http.StatusMethodNotAllowed, "method_not_allowed", "only GET is allowed")
		}
		return htmlResponse(http.StatusOK, renderPanelHTML())
	}

	// Independent read-only external API routes (/v0/resource/plugins/cpa-quota-hub/api/v1/*)
	if strings.HasPrefix(path, fullResourcePrefix+"/api/v1/") {
		if method != http.MethodGet {
			return jsonErrorResponse(http.StatusMethodNotAllowed, "method_not_allowed", "read-only endpoint only accepts GET")
		}
		if errResp := r.authenticateReadOnly(req); errResp != nil {
			return *errResp
		}
		sub := strings.TrimPrefix(path, fullResourcePrefix+"/api/v1")
		return r.dispatchAPI(req, sub, "read_only_token", false)
	}

	// Management API routes (/v0/management/plugins/cpa-quota-hub/v1/*)
	// Already authenticated by CPA's management key middleware.
	mgmtPrefix := fullMgmtPrefix + "/plugins/" + pluginID + "/v1"
	if strings.HasPrefix(path, mgmtPrefix+"/") {
		sub := strings.TrimPrefix(path, mgmtPrefix)
		switch sub {
		case "/refresh":
			if method != http.MethodPost {
				return jsonErrorResponse(http.StatusMethodNotAllowed, "method_not_allowed", "use POST for refresh")
			}
			return r.dispatchAPI(req, "/quotas", "management_key", true)
		case "/quotas", "/summary", "/status":
			if method != http.MethodGet {
				return jsonErrorResponse(http.StatusMethodNotAllowed, "method_not_allowed", "use GET for this endpoint")
			}
			forceRefresh := parseBoolQuery(req.Query, "refresh")
			return r.dispatchAPI(req, sub, "management_key", forceRefresh)
		}
	}

	return jsonErrorResponse(http.StatusNotFound, "not_found", "unknown plugin route")
}

func (r *pluginRuntime) authenticateReadOnly(req managementRequest) *managementResponse {
	r.mu.RLock()
	cfg := r.cfg
	r.mu.RUnlock()

	// Fail closed: never expose quota data on resource routes unless read-only tokens are configured.
	if len(cfg.ReadOnlyTokens) == 0 {
		resp := jsonErrorResponse(http.StatusForbidden, "read_only_api_disabled", "read-only external API is disabled; configure read-only-tokens to enable it")
		return &resp
	}

	// Reject query string tokens to prevent accidental credential leakage in access logs.
	if req.Query != nil {
		for _, badParam := range []string{"token", "api_key", "key", "access_token"} {
			if strings.TrimSpace(req.Query.Get(badParam)) != "" {
				resp := jsonErrorResponse(http.StatusBadRequest, "query_token_forbidden", "pass authentication token via Authorization: Bearer or X-Quota-Token header, not query parameters")
				return &resp
			}
		}
	}

	candidate := extractHeaderToken(req.Headers, "X-Quota-Token", true)
	if candidate == "" {
		resp := unauthorizedResponse("missing authentication token (use Authorization: Bearer <token> or X-Quota-Token header)")
		return &resp
	}
	if !cfg.verifyReadOnlyToken(candidate) {
		resp := unauthorizedResponse("invalid read-only authentication token")
		return &resp
	}
	return nil
}

func (r *pluginRuntime) dispatchAPI(req managementRequest, subPath, authMode string, forceRefresh bool) managementResponse {
	r.mu.RLock()
	cfg := r.cfg
	r.mu.RUnlock()

	if subPath == "/status" {
		return r.handleStatus(cfg, authMode)
	}

	// Read-only callers may request ?refresh=true only if explicitly enabled and outside refresh cooldown.
	if authMode == "read_only_token" && parseBoolQuery(req.Query, "refresh") {
		if !cfg.AllowReadOnlyRefresh {
			return jsonErrorResponse(http.StatusForbidden, "refresh_forbidden", "cache-bypass refresh is disabled for read-only tokens")
		}
		forceRefresh = true
	}

	mgmtKey := cfg.InternalManagementKey
	if authMode == "management_key" {
		if reqMgmtKey := extractHeaderToken(req.Headers, "X-Management-Key", true); reqMgmtKey != "" {
			mgmtKey = reqMgmtKey
		}
	}

	snap, cacheHit, err := r.getOrRefreshSnapshot(context.Background(), cfg, mgmtKey, forceRefresh)
	if err != nil {
		return jsonErrorResponse(http.StatusBadGateway, "snapshot_failed", sanitizeErrorMessage(err.Error()))
	}

	channelFilter := parseChannelFilter(req.Query)
	includeDisabled := cfg.IncludeDisabled || parseBoolQuery(req.Query, "include_disabled")
	includeModels := cfg.IncludeModels
	if req.Query != nil && strings.TrimSpace(req.Query.Get("include_models")) != "" {
		includeModels = parseBoolQuery(req.Query, "include_models")
	}

	filtered := make([]accountQuotaOut, 0, len(snap.accounts))
	for _, acc := range snap.accounts {
		if !includeDisabled && acc.CredentialState == "disabled" {
			continue
		}
		if len(channelFilter) > 0 && !channelFilter[acc.Channel] {
			continue
		}
		copyAcc := acc
		if !includeModels {
			copyAcc.Models = nil
		}
		filtered = append(filtered, copyAcc)
	}

	summary := buildSnapshotSummary(filtered, snap.skippedRecords, snap.disabledCount, includeDisabled)
	payload := quotaSnapshotResponse{
		SchemaVersion: apiSchemaVersion,
		Plugin: pluginInfo{
			ID:      pluginID,
			Name:    pluginDisplayName,
			Version: pluginVersion,
		},
		Instance: instanceInfo{
			ID:    cfg.InstanceID,
			Label: cfg.InstanceLabel,
		},
		AuthMode:  authMode,
		FetchedAt: snap.fetchedAt,
		Cache: cacheMetadata{
			Hit:        cacheHit,
			TTLSeconds: int64(cfg.CacheTTL.Seconds()),
			ExpiresAt:  snap.expiresAt,
		},
		Summary: summary,
	}
	if subPath == "/quotas" {
		payload.Accounts = filtered
	}
	return jsonResponse(http.StatusOK, payload)
}

func (r *pluginRuntime) handleStatus(cfg pluginConfig, authMode string) managementResponse {
	r.mu.RLock()
	snap := r.cache
	r.mu.RUnlock()

	cacheInfo := statusCache{
		TTLSeconds: int64(cfg.CacheTTL.Seconds()),
	}
	if snap != nil {
		cacheInfo.HasSnapshot = true
		ft := snap.fetchedAt
		et := snap.expiresAt
		cacheInfo.FetchedAt = &ft
		cacheInfo.ExpiresAt = &et
	}

	resp := statusResponse{
		SchemaVersion: apiSchemaVersion,
		Plugin: pluginInfo{
			ID:      pluginID,
			Name:    pluginDisplayName,
			Version: pluginVersion,
		},
		Instance: instanceInfo{
			ID:    cfg.InstanceID,
			Label: cfg.InstanceLabel,
		},
		AuthMode:           authMode,
		ReadOnlyAPIEnabled: len(cfg.ReadOnlyTokens) > 0,
		ReadOnlyTokenCount: len(cfg.ReadOnlyTokens),
		AllowReadOnlyForce: cfg.AllowReadOnlyRefresh,
		Cache:              cacheInfo,
		Config: statusConfig{
			RequestTimeoutSeconds:    int64(cfg.RequestTimeout.Seconds()),
			RefreshCooldownSeconds:   int64(cfg.RefreshCooldown.Seconds()),
			MaxConcurrency:           cfg.MaxConcurrency,
			IncludeDisabled:          cfg.IncludeDisabled,
			IncludeModels:            cfg.IncludeModels,
			ExposeIdentity:           cfg.ExposeIdentity,
			DynamicPluginQuotaBridge: cfg.EnableDynamicBridge,
		},
		BuiltInChannels: append([]string(nil), builtInChannelList...),
		Endpoints: map[string]any{
			"management": map[string]string{
				"quotas":  fullMgmtPrefix + mgmtQuotasRoute,
				"summary": fullMgmtPrefix + mgmtSummaryRoute,
				"status":  fullMgmtPrefix + mgmtStatusRoute,
				"refresh": fullMgmtPrefix + mgmtRefreshRoute,
			},
			"read_only": map[string]string{
				"quotas":  fullResourcePrefix + resQuotasPath,
				"summary": fullResourcePrefix + resSummaryPath,
				"status":  fullResourcePrefix + resStatusPath,
			},
			"panel": fullResourcePrefix + resPanelPath,
		},
	}
	return jsonResponse(http.StatusOK, resp)
}

func (r *pluginRuntime) getOrRefreshSnapshot(ctx context.Context, cfg pluginConfig, mgmtKey string, forceRefresh bool) (cachedSnapshot, bool, error) {
	now := r.nowFn()

	r.mu.Lock()
	// Serve cache if fresh and not forced (or if forced within refresh cooldown).
	if r.cache != nil {
		fresh := cfg.CacheTTL > 0 && now.Before(r.cache.expiresAt)
		inCooldown := forceRefresh && cfg.RefreshCooldown > 0 && now.Sub(r.lastRefresh) < cfg.RefreshCooldown
		if (fresh && !forceRefresh) || inCooldown {
			snap := *r.cache
			r.mu.Unlock()
			return snap, true, nil
		}
	}

	// Singleflight deduplication: share an in-progress scan across concurrent callers.
	if r.inFlight != nil {
		flight := r.inFlight
		r.mu.Unlock()
		<-flight.done
		return flight.snap, false, flight.err
	}

	flight := &inFlightScan{done: make(chan struct{})}
	r.inFlight = flight
	r.mu.Unlock()

	snap, err := r.executeScan(ctx, cfg, mgmtKey)

	r.mu.Lock()
	flight.snap = snap
	flight.err = err
	if err == nil {
		copied := snap
		r.cache = &copied
		r.lastRefresh = snap.fetchedAt
	}
	if r.inFlight == flight {
		r.inFlight = nil
	}
	close(flight.done)
	r.mu.Unlock()

	return snap, false, err
}

func (r *pluginRuntime) executeScan(ctx context.Context, cfg pluginConfig, mgmtKey string) (cachedSnapshot, error) {
	entries, err := r.host.listAuth(ctx)
	if err != nil {
		return cachedSnapshot{}, err
	}

	var dynamicProviders map[string]string
	if cfg.EnableDynamicBridge && r.bridge != nil && mgmtKey != "" && cfg.ManagementBaseURL != "" {
		bridgeCtx, cancel := context.WithTimeout(ctx, minDuration(cfg.RequestTimeout, 8*time.Second))
		if providers, errProv := r.bridge.listQuotaProviders(bridgeCtx, cfg.ManagementBaseURL, mgmtKey); errProv == nil {
			dynamicProviders = providers
		}
		cancel()
	}

	sc := scanContext{
		host:             r.host,
		bridge:           r.bridge,
		cfg:              cfg,
		mgmtKey:          mgmtKey,
		dynamicProviders: dynamicProviders,
	}

	type workItem struct {
		idx   int
		entry hostAuthFileEntry
		seq   int
	}
	var work []workItem
	skipped := 0
	disabledTotal := 0
	channelSeq := make(map[string]int)

	// Sort entries deterministically by channel + auth_index before assigning sequence labels.
	sortedEntries := append([]hostAuthFileEntry(nil), entries...)
	sort.Slice(sortedEntries, func(i, j int) bool {
		ci, cj := normalizedChannel(sortedEntries[i]), normalizedChannel(sortedEntries[j])
		if ci != cj {
			return ci < cj
		}
		return sortedEntries[i].AuthIndex < sortedEntries[j].AuthIndex
	})

	for _, entry := range sortedEntries {
		if isNoiseCredential(entry) {
			skipped++
			continue
		}
		if entry.Disabled {
			disabledTotal++
		}
		ch := normalizedChannel(entry)
		channelSeq[ch]++
		work = append(work, workItem{
			idx:   len(work),
			entry: entry,
			seq:   channelSeq[ch],
		})
	}

	results := make([]accountQuotaOut, len(work))
	concurrency := cfg.MaxConcurrency
	if concurrency < 1 {
		concurrency = 1
	}
	if len(work) > 0 {
		sem := make(chan struct{}, concurrency)
		var wg sync.WaitGroup
		for _, item := range work {
			wg.Add(1)
			sem <- struct{}{}
			go func(w workItem) {
				defer wg.Done()
				defer func() { <-sem }()
				results[w.idx] = fetchAccountQuota(ctx, sc, w.entry, w.seq)
			}(item)
		}
		wg.Wait()
	}

	fetchedAt := r.nowFn()
	return cachedSnapshot{
		fetchedAt:      fetchedAt,
		expiresAt:      fetchedAt.Add(cfg.CacheTTL),
		accounts:       results,
		skippedRecords: skipped,
		disabledCount:  disabledTotal,
	}, nil
}

func buildSnapshotSummary(accounts []accountQuotaOut, skippedRecords, totalDisabled int, includeDisabled bool) snapshotSummary {
	summary := snapshotSummary{
		SkippedRecords: skippedRecords,
		DisabledAccounts: totalDisabled,
		ByChannel:      make(map[string]*channelSummary),
	}

	type winAccum struct {
		count    int
		sum      float64
		min      float64
		max      float64
		earliest *time.Time
	}
	type chAccum struct {
		remSum   float64
		remCount int
		minRem   float64
		hasRem   bool
		earliest *time.Time
		windows  map[string]*winAccum
	}
	accums := make(map[string]*chAccum)

	for _, acc := range accounts {
		summary.TotalAccounts++
		ch := acc.Channel
		if ch == "" {
			ch = "unknown"
		}
		cs := summary.ByChannel[ch]
		if cs == nil {
			cs = &channelSummary{Channel: ch}
			summary.ByChannel[ch] = cs
			accums[ch] = &chAccum{windows: make(map[string]*winAccum)}
		}
		ca := accums[ch]
		cs.TotalAccounts++

		if acc.CredentialState == "disabled" {
			cs.DisabledAccounts++
			if !includeDisabled {
				continue
			}
		}

		if acc.Supported {
			summary.SupportedAccounts++
			cs.SupportedAccounts++
		} else {
			summary.UnsupportedAccounts++
			cs.UnsupportedAccounts++
		}

		switch acc.Status {
		case "available":
			summary.AvailableAccounts++
			cs.AvailableAccounts++
		case "exhausted":
			summary.ExhaustedAccounts++
			cs.ExhaustedAccounts++
		case "error":
			summary.ErrorAccounts++
			cs.ErrorAccounts++
		}

		// Aggregate window-level remaining percentages & reset times.
		for _, w := range acc.Windows {
			if w.RemainingPercent != nil {
				val := *w.RemainingPercent
				ca.remSum += val
				ca.remCount++
				if !ca.hasRem || val < ca.minRem {
					ca.minRem = val
					ca.hasRem = true
				}
				wa := ca.windows[w.ID]
				if wa == nil {
					wa = &winAccum{min: val, max: val}
					ca.windows[w.ID] = wa
				}
				wa.count++
				wa.sum += val
				if val < wa.min {
					wa.min = val
				}
				if val > wa.max {
					wa.max = val
				}
				if w.ResetAt != nil {
					if wa.earliest == nil || w.ResetAt.Before(*wa.earliest) {
						t := *w.ResetAt
						wa.earliest = &t
					}
				}
			}
			if w.ResetAt != nil {
				if ca.earliest == nil || w.ResetAt.Before(*ca.earliest) {
					t := *w.ResetAt
					ca.earliest = &t
				}
			}
		}
	}

	for ch, cs := range summary.ByChannel {
		ca := accums[ch]
		if ca.hasRem {
			minVal := round2(ca.minRem)
			avgVal := round2(ca.remSum / float64(ca.remCount))
			cs.MinRemainingPercent = &minVal
			cs.AvgRemainingPercent = &avgVal
		}
		cs.EarliestResetAt = ca.earliest
		if len(ca.windows) > 0 {
			cs.Windows = make(map[string]*windowSummary, len(ca.windows))
			for wid, wa := range ca.windows {
				minV := round2(wa.min)
				maxV := round2(wa.max)
				avgV := round2(wa.sum / float64(wa.count))
				cs.Windows[wid] = &windowSummary{
					AccountCount:        wa.count,
					MinRemainingPercent: &minV,
					MaxRemainingPercent: &maxV,
					AvgRemainingPercent: &avgV,
					EarliestResetAt:     wa.earliest,
				}
			}
		}
	}

	return summary
}

// HTTP & query helpers

func extractHeaderToken(headers http.Header, altHeader string, allowBearer bool) string {
	if headers == nil {
		return ""
	}
	if altHeader != "" {
		if v := strings.TrimSpace(getHeaderCaseInsensitive(headers, altHeader)); v != "" {
			return v
		}
	}
	if allowBearer {
		auth := strings.TrimSpace(getHeaderCaseInsensitive(headers, "Authorization"))
		if len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
			return strings.TrimSpace(auth[7:])
		}
	}
	return ""
}

func getHeaderCaseInsensitive(headers http.Header, target string) string {
	if v := headers.Get(target); v != "" {
		return v
	}
	for k, vals := range headers {
		if strings.EqualFold(k, target) && len(vals) > 0 {
			return vals[0]
		}
	}
	return ""
}

func parseBoolQuery(q url.Values, key string) bool {
	if q == nil {
		return false
	}
	v := strings.ToLower(strings.TrimSpace(q.Get(key)))
	return v == "1" || v == "true" || v == "yes"
}

func parseChannelFilter(q url.Values) map[string]bool {
	if q == nil {
		return nil
	}
	raw := firstNonEmpty(q.Get("channel"), q.Get("provider"))
	if raw == "" {
		return nil
	}
	out := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "gemini" {
			p = "gemini-cli"
		}
		if p != "" {
			out[p] = true
		}
	}
	return out
}

func jsonResponse(status int, payload any) managementResponse {
	body, err := json.Marshal(payload)
	if err != nil {
		return jsonErrorResponse(http.StatusInternalServerError, "encode_error", "failed to encode JSON response")
	}
	return managementResponse{
		StatusCode: status,
		Headers: http.Header{
			"Content-Type":           {"application/json; charset=utf-8"},
			"Cache-Control":          {"no-store"},
			"X-Content-Type-Options": {"nosniff"},
		},
		Body: body,
	}
}

func jsonErrorResponse(status int, code, message string) managementResponse {
	return jsonResponse(status, apiErrorEnvelope{
		Error: apiErrorBody{
			Code:    code,
			Message: message,
		},
	})
}

func unauthorizedResponse(message string) managementResponse {
	resp := jsonErrorResponse(http.StatusUnauthorized, "unauthorized", message)
	resp.Headers.Set("WWW-Authenticate", `Bearer realm="cpa-quota-hub"`)
	return resp
}

func htmlResponse(status int, html string) managementResponse {
	return managementResponse{
		StatusCode: status,
		Headers: http.Header{
			"Content-Type":           {"text/html; charset=utf-8"},
			"Cache-Control":          {"no-store"},
			"X-Content-Type-Options": {"nosniff"},
		},
		Body: []byte(html),
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a <= 0 {
		return b
	}
	if a < b {
		return a
	}
	return b
}
