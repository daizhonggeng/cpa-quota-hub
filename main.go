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
				{Name: "read-only-tokens", Type: "array", Description: "Dedicated read-only Bearer tokens (plaintext >=12 chars or sha256:<hex>) for /v0/resource/plugins/cpa-quota-hub/api/v1/*. Empty disables the read-only API (fail-closed)."},
				{Name: "allow-readonly-refresh", Type: "boolean", Default: false, Description: "Allow read-only token callers to pass ?refresh=true (subject to refresh-cooldown)."},
				{Name: "cache-ttl", Type: "string", Default: "5m", Description: "Quota snapshot cache duration (e.g. 5m, 15m)."},
				{Name: "refresh-cooldown", Type: "string", Default: "30s", Description: "Minimum interval between forced upstream quota refreshes."},
				{Name: "request-timeout", Type: "string", Default: "20s", Description: "Per-account upstream HTTP timeout (3s..120s)."},
				{Name: "max-concurrency", Type: "integer", Default: 6, Description: "Maximum concurrent upstream quota requests (1..32)."},
				{Name: "include-disabled", Type: "boolean", Default: false, Description: "Include disabled credentials in default responses."},
				{Name: "include-models", Type: "boolean", Default: true, Description: "Include per-model quota breakdown (e.g. Antigravity models) in /quotas."},
				{Name: "expose-identity", Type: "boolean", Default: false, Description: "Expose masked email/file identifiers as account labels instead of anonymous sequential labels."},
				{Name: "opencode-go-base-url", Type: "string", Default: defaultOpenCodeBaseURL, Description: "Upstream OpenCode Go API base URL used for /usage queries."},
				{Name: "management-base-url", Type: "string", Default: defaultManagementURL, Description: "Local CPA Management API base URL for dynamically querying installed QuotaProvider plugins."},
				{Name: "internal-management-key", Type: "string", Description: "Optional local CPA management key so read-only token requests can also query third-party QuotaProvider plugins beyond built-in channels."},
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
			{Method: http.MethodGet, Path: mgmtStatusRoute, Description: "Return plugin status, cache metadata, and active endpoint configuration."},
			{Method: http.MethodPost, Path: mgmtRefreshRoute, Description: "Force refresh quota snapshot and return updated multi-channel quota data."},
		},
		Resources: []resourceRoute{
			{Path: resQuotasPath, Menu: "", Description: "Read-only token-authenticated full multi-channel quota snapshot API."},
			{Path: resSummaryPath, Menu: "", Description: "Read-only token-authenticated channel summary API."},
			{Path: resStatusPath, Menu: "", Description: "Read-only token-authenticated plugin status API."},
			{Path: resPanelPath, Menu: "Quota Hub", Description: "Embedded multi-channel quota status overview page."},
		},
	}
}
