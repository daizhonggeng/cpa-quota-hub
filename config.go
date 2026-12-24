package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	defaultCacheTTL        = 5 * time.Minute
	defaultRequestTimeout  = 20 * time.Second
	defaultRefreshCooldown = 30 * time.Second
	defaultMaxConcurrency  = 6
	defaultOpenCodeBaseURL = "https://opencode.ai/zen/go/v1"
	defaultManagementURL   = "http://127.0.0.1:8317"
	minRequestTimeout      = 3 * time.Second
	maxRequestTimeout      = 120 * time.Second
	maxAllowedConcurrency  = 32
)

type pluginConfig struct {
	InstanceID            string
	InstanceLabel         string
	SecondaryTokens       []tokenDigest
	CacheTTL              time.Duration
	RequestTimeout        time.Duration
	RefreshCooldown       time.Duration
	MaxConcurrency        int
	IncludeDisabled       bool
	IncludeModels         bool
	ExposeIdentity        bool
	OpenCodeGoBaseURL     string
	ManagementBaseURL     string
	InternalManagementKey string
	EnableDynamicBridge   bool
}

type tokenDigest struct {
	sum [sha256.Size]byte
}

type rawPluginConfig struct {
	InstanceID           string   `yaml:"instance-id"`
	InstanceIDSnake      string   `yaml:"instance_id"`
	InstanceLabel        string   `yaml:"instance-label"`
	InstanceLabelSnake   string   `yaml:"instance_label"`
	APITokens            []string `yaml:"api-tokens"`
	APITokensSnake       []string `yaml:"api_tokens"`
	CacheTTL             string   `yaml:"cache-ttl"`
	CacheTTLSnake        string   `yaml:"cache_ttl"`
	CacheTTLSeconds      *int64   `yaml:"cache-ttl-seconds"`
	CacheTTLSecondsSnake *int64   `yaml:"cache_ttl_seconds"`
	RequestTimeout       string   `yaml:"request-timeout"`
	RequestTimeoutSnake  string   `yaml:"request_timeout"`
	RefreshCooldown      string   `yaml:"refresh-cooldown"`
	RefreshCooldownSnake string   `yaml:"refresh_cooldown"`
	MaxConcurrency       *int     `yaml:"max-concurrency"`
	MaxConcurrencySnake  *int     `yaml:"max_concurrency"`
	IncludeDisabled      *bool    `yaml:"include-disabled"`
	IncludeDisabledSnake *bool    `yaml:"include_disabled"`
	IncludeModels        *bool    `yaml:"include-models"`
	IncludeModelsSnake   *bool    `yaml:"include_models"`
	ExposeIdentity       *bool    `yaml:"expose-identity"`
	ExposeIdentitySnake  *bool    `yaml:"expose_identity"`
	OpenCodeGoBaseURL    string   `yaml:"opencode-go-base-url"`
	OpenCodeGoBaseSnake  string   `yaml:"opencode_go_base_url"`
	ManagementBaseURL    string   `yaml:"management-base-url"`
	ManagementBaseSnake  string   `yaml:"management_base_url"`
	InternalMgmtKey      string   `yaml:"internal-management-key"`
	InternalMgmtKeySnake string   `yaml:"internal_management_key"`
	EnableDynamicBridge  *bool    `yaml:"enable-dynamic-bridge"`
	EnableDynamicSnake   *bool    `yaml:"enable_dynamic_bridge"`
}

func defaultPluginConfig() pluginConfig {
	hostName, _ := os.Hostname()
	return pluginConfig{
		InstanceID:          strings.TrimSpace(hostName),
		InstanceLabel:       strings.TrimSpace(hostName),
		CacheTTL:            defaultCacheTTL,
		RequestTimeout:      defaultRequestTimeout,
		RefreshCooldown:     defaultRefreshCooldown,
		MaxConcurrency:      defaultMaxConcurrency,
		IncludeDisabled:     false,
		IncludeModels:       true,
		ExposeIdentity:      false,
		OpenCodeGoBaseURL:   defaultOpenCodeBaseURL,
		ManagementBaseURL:   defaultManagementURL,
		EnableDynamicBridge: true,
	}
}

func decodeLifecycleConfig(raw []byte) (pluginConfig, error) {
	cfg := defaultPluginConfig()
	if len(strings.TrimSpace(string(raw))) == 0 {
		return cfg, nil
	}
	var req lifecycleRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		var rawStringReq struct {
			ConfigYAML string `json:"config_yaml"`
		}
		if err2 := json.Unmarshal(raw, &rawStringReq); err2 != nil {
			return cfg, fmt.Errorf("decode lifecycle request: %w", err)
		}
		return parsePluginConfigYAML(rawStringReq.ConfigYAML)
	}
	return parsePluginConfigYAML(string(req.ConfigYAML))
}

func parsePluginConfigYAML(configYAML string) (pluginConfig, error) {
	cfg := defaultPluginConfig()
	if strings.TrimSpace(configYAML) == "" {
		return cfg, nil
	}

	var raw rawPluginConfig
	if err := yaml.Unmarshal([]byte(configYAML), &raw); err != nil {
		return cfg, fmt.Errorf("parse plugin config YAML: %w", err)
	}

	if v := firstNonEmpty(raw.InstanceID, raw.InstanceIDSnake); v != "" {
		cfg.InstanceID = v
	}
	if v := firstNonEmpty(raw.InstanceLabel, raw.InstanceLabelSnake); v != "" {
		cfg.InstanceLabel = v
	} else if cfg.InstanceID != "" {
		cfg.InstanceLabel = cfg.InstanceID
	}

	rawTokens := append([]string{}, raw.APITokens...)
	rawTokens = append(rawTokens, raw.APITokensSnake...)
	tokens, err := parseTokenDigests(rawTokens)
	if err != nil {
		return cfg, err
	}
	cfg.SecondaryTokens = tokens

	if b := firstBool(raw.IncludeDisabled, raw.IncludeDisabledSnake); b != nil {
		cfg.IncludeDisabled = *b
	}
	if b := firstBool(raw.IncludeModels, raw.IncludeModelsSnake); b != nil {
		cfg.IncludeModels = *b
	}
	if b := firstBool(raw.ExposeIdentity, raw.ExposeIdentitySnake); b != nil {
		cfg.ExposeIdentity = *b
	}
	if b := firstBool(raw.EnableDynamicBridge, raw.EnableDynamicSnake); b != nil {
		cfg.EnableDynamicBridge = *b
	}

	if sec := firstInt64(raw.CacheTTLSeconds, raw.CacheTTLSecondsSnake); sec != nil {
		if *sec < 0 {
			return cfg, fmt.Errorf("invalid cache-ttl-seconds %d", *sec)
		}
		cfg.CacheTTL = time.Duration(*sec) * time.Second
	}
	if s := firstNonEmpty(raw.CacheTTL, raw.CacheTTLSnake); s != "" {
		d, err := parseFlexibleDuration(s)
		if err != nil || d < 0 {
			return cfg, fmt.Errorf("invalid cache-ttl %q", s)
		}
		cfg.CacheTTL = d
	}
	if s := firstNonEmpty(raw.RequestTimeout, raw.RequestTimeoutSnake); s != "" {
		d, err := parseFlexibleDuration(s)
		if err != nil || d < minRequestTimeout || d > maxRequestTimeout {
			return cfg, fmt.Errorf("invalid request-timeout %q (must be between %s and %s)", s, minRequestTimeout, maxRequestTimeout)
		}
		cfg.RequestTimeout = d
	}
	if s := firstNonEmpty(raw.RefreshCooldown, raw.RefreshCooldownSnake); s != "" {
		d, err := parseFlexibleDuration(s)
		if err != nil || d < 0 {
			return cfg, fmt.Errorf("invalid refresh-cooldown %q", s)
		}
		cfg.RefreshCooldown = d
	}
	if n := firstInt(raw.MaxConcurrency, raw.MaxConcurrencySnake); n != nil {
		if *n < 1 || *n > maxAllowedConcurrency {
			return cfg, fmt.Errorf("invalid max-concurrency %d (must be 1..%d)", *n, maxAllowedConcurrency)
		}
		cfg.MaxConcurrency = *n
	}

	if v := firstNonEmpty(raw.OpenCodeGoBaseURL, raw.OpenCodeGoBaseSnake); v != "" {
		cleaned, err := validateHTTPURL("opencode-go-base-url", v, false)
		if err != nil {
			return cfg, err
		}
		cfg.OpenCodeGoBaseURL = strings.TrimRight(cleaned, "/")
	}
	if v := firstNonEmpty(raw.ManagementBaseURL, raw.ManagementBaseSnake); v != "" {
		cleaned, err := validateHTTPURL("management-base-url", v, true)
		if err != nil {
			return cfg, err
		}
		cfg.ManagementBaseURL = strings.TrimRight(cleaned, "/")
	}
	if v := firstNonEmpty(raw.InternalMgmtKey, raw.InternalMgmtKeySnake); v != "" {
		cfg.InternalManagementKey = v
	}

	return cfg, nil
}

// parseFlexibleDuration accepts Go duration strings ("5m", "300s", "1h") as well as plain integer seconds ("300").
func parseFlexibleDuration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	if secs, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Duration(secs) * time.Second, nil
	}
	return time.ParseDuration(s)
}

func parseTokenDigests(rawTokens []string) ([]tokenDigest, error) {
	if len(rawTokens) == 0 {
		return nil, nil
	}
	seen := make(map[[sha256.Size]byte]struct{}, len(rawTokens))
	out := make([]tokenDigest, 0, len(rawTokens))
	for _, entry := range rawTokens {
		val := strings.TrimSpace(entry)
		if val == "" {
			continue
		}
		var digest [sha256.Size]byte
		if strings.HasPrefix(strings.ToLower(val), "sha256:") {
			hexPart := strings.TrimSpace(val[len("sha256:"):])
			decoded, err := hex.DecodeString(hexPart)
			if err != nil || len(decoded) != sha256.Size {
				return nil, fmt.Errorf("invalid sha256 api token digest")
			}
			copy(digest[:], decoded)
		} else {
			if len(val) < 12 {
				return nil, fmt.Errorf("api token must be at least 12 characters (or sha256:<hex>)")
			}
			digest = sha256.Sum256([]byte(val))
		}
		if _, dup := seen[digest]; dup {
			continue
		}
		seen[digest] = struct{}{}
		out = append(out, tokenDigest{sum: digest})
	}
	return out, nil
}

func (c pluginConfig) verifySecondaryToken(candidate string) bool {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" || len(c.SecondaryTokens) == 0 {
		return false
	}
	candidateSum := sha256.Sum256([]byte(candidate))
	matched := 0
	for i := range c.SecondaryTokens {
		if subtle.ConstantTimeCompare(candidateSum[:], c.SecondaryTokens[i].sum[:]) == 1 {
			matched = 1
		}
	}
	return matched == 1
}

func validateHTTPURL(fieldName, raw string, allowHTTP bool) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return "", fmt.Errorf("invalid %s", fieldName)
	}
	if parsed.User != nil {
		return "", fmt.Errorf("%s must not include embedded credentials", fieldName)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		return parsed.String(), nil
	case "http":
		if allowHTTP {
			return parsed.String(), nil
		}
		return "", fmt.Errorf("%s must use https", fieldName)
	default:
		return "", fmt.Errorf("%s has unsupported scheme %q", fieldName, parsed.Scheme)
	}
}

func firstBool(values ...*bool) *bool {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}

func firstInt(values ...*int) *int {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}

func firstInt64(values ...*int64) *int64 {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}
