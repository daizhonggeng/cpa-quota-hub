package main

import "net/http"

func main() {}

func pluginRegistration() registration {
	return registration{
		SchemaVersion: schemaVersion,
		Metadata: metadata{
			Name:             pluginDisplayName,
			Version:          pluginVersion,
			Author:           "daizhonggeng",
			GitHubRepository: "https://github.com/daizhonggeng/cpa-quota-hub",
			ConfigFields: []configField{
				{Name: "instance-id", Type: "string", Description: "Stable identifier for this CPA instance in multi-node aggregation."},
				{Name: "instance-label", Type: "string", Description: "Human-readable display name for this CPA instance."},
				{Name: "api-tokens", Type: "array", Description: "Optional secondary X-Quota-Token allowlist (plaintext >=12 chars or sha256:<hex>) enforced in addition to the CPA Management Key."},
				{Name: "cache-ttl", Type: "string", Default: "5m", Description: "Quota snapshot cache duration (e.g. 5m, 15m, or plain seconds like 300). Set 0s to disable caching."},
				{Name: "refresh-cooldown", Type: "string", Default: "30s", Description: "Minimum interval between forced upstream quota refreshes."},
				{Name: "request-timeout", Type: "string", Default: "20s", Description: "Per-account upstream HTTP timeout (3s..120s)."},
				{Name: "max-concurrency", Type: "integer", Default: 6, Description: "Maximum concurrent upstream quota requests (1..32)."},
				{Name: "include-disabled", Type: "boolean", Default: false, Description: "Include disabled credentials as placeholder entries (disabled credentials are never queried upstream)."},
				{Name: "include-models", Type: "boolean", Default: true, Description: "Include per-model quota breakdown (e.g. Antigravity models) in /quotas."},
				{Name: "expose-identity", Type: "boolean", Default: false, Description: "Expose masked email/file identifiers as account labels instead of anonymous sequential labels."},
				{Name: "opencode-go-base-url", Type: "string", Default: defaultOpenCodeBaseURL, Description: "Upstream OpenCode Go API base URL used for /usage queries."},
				{Name: "management-base-url", Type: "string", Default: defaultManagementURL, Description: "Local CPA Management API base URL for dynamically querying installed QuotaProvider plugins."},
				{Name: "internal-management-key", Type: "string", Description: "Optional local CPA management key override for dynamic QuotaProvider plugin bridging."},
				{Name: "enable-dynamic-bridge", Type: "boolean", Default: true, Description: "Automatically discover and query third-party CPA QuotaProvider plugins via local management API when available."},
			},
		},
		Capabilities: registrationCapabilities{
			ManagementAPI: true,
		},
	}
}

func managementRegistration() managementRegistrationResponse {
	return managementRegistrationResponse{
		Routes: []managementRoute{
			{Method: http.MethodGet, Path: mgmtQuotasRoute, Description: "Return normalized, sanitized multi-channel quota snapshot (Management Key authenticated)."},
			{Method: http.MethodGet, Path: mgmtSummaryRoute, Description: "Return compact channel-level aggregated quota summary (Management Key authenticated)."},
			{Method: http.MethodGet, Path: mgmtStatusRoute, Description: "Return plugin status, cache state, and active endpoint configuration."},
			{Method: http.MethodPost, Path: mgmtRefreshRoute, Description: "Force refresh quota snapshot and return updated multi-channel quota data."},
		},
		Resources: []resourceRoute{
			{Path: resPanelPath, Menu: "Quota Hub", Description: "Static multi-channel quota overview page."},
		},
	}
}
