package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"time"
)

const (
	pluginID          = "cpa-quota-hub"
	pluginDisplayName = "CPA Quota Hub"
	pluginVersion     = "0.4.0"
	apiSchemaVersion  = "1.0"

	abiVersion    uint32 = 1
	schemaVersion uint32 = 6

	methodPluginRegister     = "plugin.register"
	methodPluginReconfigure  = "plugin.reconfigure"
	methodPluginShutdown     = "plugin.shutdown"
	methodManagementRegister = "management.register"
	methodManagementHandle   = "management.handle"

	methodHostHTTPDo         = "host.http.do"
	methodHostLog            = "host.log"
	methodHostAuthList       = "host.auth.list"
	methodHostAuthGet        = "host.auth.get"
	methodHostAuthGetRuntime = "host.auth.get_runtime"

	// Authenticated Management API routes (/v0/management/...)
	mgmtQuotasRoute  = "/plugins/cpa-quota-hub/v1/quotas"
	mgmtSummaryRoute = "/plugins/cpa-quota-hub/v1/summary"
	mgmtStatusRoute  = "/plugins/cpa-quota-hub/v1/status"
	mgmtRefreshRoute = "/plugins/cpa-quota-hub/v1/refresh"

	// Static-only UI resource route (/v0/resource/plugins/cpa-quota-hub/panel)
	resPanelPath = "/panel"

	fullMgmtPrefix     = "/v0/management"
	fullResourcePrefix = "/v0/resource/plugins/" + pluginID
)

// RPC C-ABI JSON envelope types

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}

type envelopeError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	Retryable  bool   `json:"retryable,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

type lifecycleRequest struct {
	ConfigYAML []byte `json:"config_yaml"`
}

type registrationCapabilities struct {
	ManagementAPI bool `json:"management_api"`
}

type registration struct {
	SchemaVersion uint32                   `json:"schema_version"`
	Metadata      metadata                 `json:"metadata"`
	Capabilities  registrationCapabilities `json:"capabilities"`
}

type metadata struct {
	Name             string        `json:"Name"`
	Version          string        `json:"Version"`
	Author           string        `json:"Author"`
	GitHubRepository string        `json:"GitHubRepository"`
	Logo             string        `json:"Logo,omitempty"`
	ConfigFields     []configField `json:"ConfigFields"`
}

type configField struct {
	Name        string   `json:"Name"`
	Type        string   `json:"Type"`
	Default     any      `json:"Default,omitempty"`
	EnumValues  []string `json:"EnumValues,omitempty"`
	Description string   `json:"Description"`
}

type managementRegistrationResponse struct {
	Routes    []managementRoute `json:"routes,omitempty"`
	Resources []resourceRoute   `json:"resources,omitempty"`
}

type managementRoute struct {
	Method      string `json:"Method"`
	Path        string `json:"Path"`
	Description string `json:"Description,omitempty"`
}

type resourceRoute struct {
	Path        string `json:"Path"`
	Menu        string `json:"Menu"`
	Description string `json:"Description,omitempty"`
}

type managementRequest struct {
	Method         string      `json:"Method"`
	Path           string      `json:"Path"`
	Headers        http.Header `json:"Headers"`
	Query          url.Values  `json:"Query"`
	Body           []byte      `json:"Body"`
	HostCallbackID string      `json:"host_callback_id,omitempty"`
}

type managementResponse struct {
	StatusCode int         `json:"StatusCode"`
	Headers    http.Header `json:"Headers"`
	Body       []byte      `json:"Body"`
}

// Host callback request/response structs

type hostAuthListResponse struct {
	Files []hostAuthFileEntry `json:"files"`
}

type hostAuthFileEntry struct {
	ID             string    `json:"id,omitempty"`
	AuthIndex      string    `json:"auth_index,omitempty"`
	Name           string    `json:"name"`
	Type           string    `json:"type,omitempty"`
	Provider       string    `json:"provider,omitempty"`
	Label          string    `json:"label,omitempty"`
	Status         string    `json:"status,omitempty"`
	StatusMessage  string    `json:"status_message,omitempty"`
	Disabled       bool      `json:"disabled,omitempty"`
	Unavailable    bool      `json:"unavailable,omitempty"`
	RuntimeOnly    bool      `json:"runtime_only,omitempty"`
	Source         string    `json:"source,omitempty"`
	Path           string    `json:"path,omitempty"`
	Email          string    `json:"email,omitempty"`
	ProjectID      string    `json:"project_id,omitempty"`
	AccountType    string    `json:"account_type,omitempty"`
	Account        string    `json:"account,omitempty"`
	AccountID      string    `json:"account_id,omitempty"`
	Priority       int       `json:"priority,omitempty"`
	Note           string    `json:"note,omitempty"`
	BaseURL        string    `json:"base_url,omitempty"`
	NextRetryAfter time.Time `json:"next_retry_after,omitempty"`

	Success        *int64          `json:"success,omitempty"`
	Failed         *int64          `json:"failed,omitempty"`
	RecentRequests []recentRequest `json:"recent_requests,omitempty"`
}

type hostAuthGetRequest struct {
	AuthIndex string `json:"auth_index"`
}

type hostAuthGetResponse struct {
	AuthIndex string          `json:"auth_index"`
	Name      string          `json:"name,omitempty"`
	Path      string          `json:"path,omitempty"`
	JSON      json.RawMessage `json:"json"`
}

type hostAuthGetRuntimeResponse struct {
	Auth hostAuthFileEntry `json:"auth"`
}

type hostHTTPRequest struct {
	HostCallbackID string              `json:"host_callback_id,omitempty"`
	Method         string              `json:"method,omitempty"`
	URL            string              `json:"url,omitempty"`
	Headers        map[string][]string `json:"headers,omitempty"`
	Body           []byte              `json:"body,omitempty"`
}

type hostHTTPResponse struct {
	StatusCode int                 `json:"StatusCode"`
	Headers    map[string][]string `json:"Headers,omitempty"`
	Body       []byte              `json:"Body,omitempty"`
}

func (r *hostHTTPResponse) UnmarshalJSON(data []byte) error {
	var raw struct {
		StatusCode      int                 `json:"StatusCode"`
		StatusCodeSnake int                 `json:"status_code"`
		Headers         map[string][]string `json:"Headers"`
		HeadersLower    map[string][]string `json:"headers"`
		Body            []byte              `json:"Body"`
		BodyLower       []byte              `json:"body"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.StatusCode != 0 {
		r.StatusCode = raw.StatusCode
	} else {
		r.StatusCode = raw.StatusCodeSnake
	}
	if len(raw.Headers) > 0 {
		r.Headers = raw.Headers
	} else {
		r.Headers = raw.HeadersLower
	}
	if len(raw.Body) > 0 {
		r.Body = raw.Body
	} else {
		r.Body = raw.BodyLower
	}
	return nil
}

type hostLogRequest struct {
	Level   string         `json:"level,omitempty"`
	Message string         `json:"message,omitempty"`
	Fields  map[string]any `json:"fields,omitempty"`
}

// Normalized external quota API response structs

type quotaSnapshotResponse struct {
	SchemaVersion string            `json:"schema_version"`
	Plugin        pluginInfo        `json:"plugin"`
	Instance      instanceInfo      `json:"instance"`
	AuthMode      string            `json:"auth_mode"`
	FetchedAt     time.Time         `json:"fetched_at"`
	Cache         cacheMetadata     `json:"cache"`
	Summary       snapshotSummary   `json:"summary"`
	Accounts      []accountQuotaOut `json:"accounts,omitempty"`
}

type pluginInfo struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

type instanceInfo struct {
	ID    string `json:"id,omitempty"`
	Label string `json:"label,omitempty"`
}

type cacheMetadata struct {
	Hit              bool      `json:"hit"`
	TTLSeconds       int64     `json:"ttl_seconds"`
	AgeSeconds       int64     `json:"age_seconds"`
	RemainingSeconds int64     `json:"remaining_seconds"`
	ExpiresAt        time.Time `json:"expires_at"`
}

type snapshotSummary struct {
	TotalAccounts       int                        `json:"total_accounts"`
	SupportedAccounts   int                        `json:"supported_accounts"`
	AvailableAccounts   int                        `json:"available_accounts"`
	ExhaustedAccounts   int                        `json:"exhausted_accounts"`
	ErrorAccounts       int                        `json:"error_accounts"`
	DisabledAccounts    int                        `json:"disabled_accounts"`
	UnsupportedAccounts int                        `json:"unsupported_accounts"`
	SkippedRecords      int                        `json:"skipped_records"`
	ByChannel           map[string]*channelSummary `json:"by_channel"`
}

type channelSummary struct {
	Channel             string                    `json:"channel"`
	TotalAccounts       int                       `json:"total_accounts"`
	SupportedAccounts   int                       `json:"supported_accounts"`
	AvailableAccounts   int                       `json:"available_accounts"`
	ExhaustedAccounts   int                       `json:"exhausted_accounts"`
	ErrorAccounts       int                       `json:"error_accounts"`
	DisabledAccounts    int                       `json:"disabled_accounts"`
	UnsupportedAccounts int                       `json:"unsupported_accounts"`
	MinRemainingPercent *float64                  `json:"min_remaining_percent,omitempty"`
	AvgRemainingPercent *float64                  `json:"avg_remaining_percent,omitempty"`
	EarliestResetAt     *time.Time                `json:"earliest_reset_at,omitempty"`
	Windows             map[string]*windowSummary `json:"windows,omitempty"`
}

type windowSummary struct {
	AccountCount        int        `json:"account_count"`
	MinRemainingPercent *float64   `json:"min_remaining_percent,omitempty"`
	MaxRemainingPercent *float64   `json:"max_remaining_percent,omitempty"`
	AvgRemainingPercent *float64   `json:"avg_remaining_percent,omitempty"`
	EarliestResetAt     *time.Time `json:"earliest_reset_at,omitempty"`
}

type accountQuotaOut struct {
	AuthIndex       string         `json:"auth_index"`
	Channel         string         `json:"channel"`
	Label           string         `json:"label"`
	Plan            string         `json:"plan,omitempty"`
	Tier            string         `json:"tier,omitempty"`
	CredentialState string         `json:"credential_state"`
	Status          string         `json:"status"`
	Supported       bool           `json:"supported"`
	Source          string         `json:"source,omitempty"`
	FetchedAt       *time.Time     `json:"fetched_at,omitempty"`
	NextRetryAfter  *time.Time     `json:"next_retry_after,omitempty"`
	Windows         []quotaWindow  `json:"windows,omitempty"`
	Models          []modelQuota   `json:"models,omitempty"`
	Metrics         []quotaMetric  `json:"metrics,omitempty"`
	Credits         *creditsInfo   `json:"credits,omitempty"`
	Error           *quotaErrorOut `json:"error,omitempty"`

	RequestStats *accountRequestStats `json:"request_stats,omitempty"`
}

type quotaWindow struct {
	ID               string     `json:"id"`
	Label            string     `json:"label,omitempty"`
	UsedPercent      *float64   `json:"used_percent,omitempty"`
	RemainingPercent *float64   `json:"remaining_percent,omitempty"`
	ResetAt          *time.Time `json:"reset_at,omitempty"`
	WindowSeconds    int64      `json:"window_seconds,omitempty"`
	Description      string     `json:"description,omitempty"`
}

type modelQuota struct {
	Model            string     `json:"model"`
	Group            string     `json:"group,omitempty"`
	RemainingPercent *float64   `json:"remaining_percent,omitempty"`
	UsedPercent      *float64   `json:"used_percent,omitempty"`
	ResetAt          *time.Time `json:"reset_at,omitempty"`
}

type quotaMetric struct {
	Key      string  `json:"key"`
	Label    string  `json:"label"`
	Value    float64 `json:"value"`
	Unit     string  `json:"unit,omitempty"`
	Format   string  `json:"format,omitempty"`
	Currency string  `json:"currency,omitempty"`
}

type creditsInfo struct {
	HasCredits      bool   `json:"has_credits"`
	Unlimited       bool   `json:"unlimited"`
	Balance         string `json:"balance,omitempty"`
	OverageLimitHit bool   `json:"overage_limit_reached,omitempty"`
}

type quotaErrorOut struct {
	Code           string `json:"code"`
	Message        string `json:"message"`
	UpstreamStatus int    `json:"upstream_status,omitempty"`
}

type statusResponse struct {
	SchemaVersion       string         `json:"schema_version"`
	Plugin              pluginInfo     `json:"plugin"`
	Instance            instanceInfo   `json:"instance"`
	AuthMode            string         `json:"auth_mode"`
	SecondaryTokenGuard bool           `json:"secondary_token_guard_enabled"`
	SecondaryTokenCount int            `json:"secondary_token_count"`
	Cache               statusCache    `json:"cache"`
	Config              statusConfig   `json:"config"`
	BuiltInChannels     []string       `json:"builtin_channels"`
	Endpoints           map[string]any `json:"endpoints"`
}

type statusCache struct {
	HasSnapshot      bool       `json:"has_snapshot"`
	FetchedAt        *time.Time `json:"fetched_at,omitempty"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
	AgeSeconds       int64      `json:"age_seconds,omitempty"`
	RemainingSeconds int64      `json:"remaining_seconds,omitempty"`
	TTLSeconds       int64      `json:"ttl_seconds"`
}

type statusConfig struct {
	RequestTimeoutSeconds    int64 `json:"request_timeout_seconds"`
	RefreshCooldownSeconds   int64 `json:"refresh_cooldown_seconds"`
	MaxConcurrency           int   `json:"max_concurrency"`
	IncludeDisabled          bool  `json:"include_disabled"`
	IncludeModels            bool  `json:"include_models"`
	ExposeIdentity           bool  `json:"expose_identity"`
	DynamicPluginQuotaBridge bool  `json:"dynamic_plugin_quota_bridge"`
}

type apiErrorEnvelope struct {
	Error apiErrorBody `json:"error"`
}

type apiErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}
