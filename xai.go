package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	xaiBuildQuotaURL = "https://grok.com/grok_api_v2.GrokBuildBilling/GetGrokCreditsConfig"
	xaiAPIBaseURL    = "https://api.x.ai/v1"
)

var xaiEmptyGRPCWebFrame = []byte{0x00, 0x00, 0x00, 0x00, 0x00}

type xaiQuotaProduct struct {
	Label       string
	UsedPercent float64
}

type xaiQuotaSnapshot struct {
	UsedPercent   float64
	PeriodStartAt *time.Time
	ResetAt       *time.Time
	Products      []xaiQuotaProduct
}

func fetchXAIQuota(ctx context.Context, host hostClient, cfg pluginConfig, entry hostAuthFileEntry, raw json.RawMessage, base accountQuotaOut) accountQuotaOut {
	base.Supported = true
	base.Source = "upstream"
	doc := parseDocument(raw)
	accessToken := lookupString(doc, "access_token")
	apiKey := firstNonEmpty(lookupString(doc, "api_key"), lookupString(doc, "apiKey"))
	token := firstNonEmpty(accessToken, apiKey)
	if token == "" {
		base.Status = "error"
		base.Error = &quotaErrorOut{Code: "credential_incomplete", Message: "xAI access_token or api_key is missing"}
		return base
	}

	var billingErr error
	if accessToken != "" {
		billingResp, err := doProviderRequest(ctx, host, cfg, hostHTTPRequest{
			Method: http.MethodPost,
			URL:    xaiBuildQuotaURL,
			Body:   xaiEmptyGRPCWebFrame,
			Headers: map[string][]string{
				"Authorization": {"Bearer " + token},
				"Content-Type":  {"application/grpc-web+proto"},
				"x-grpc-web":    {"1"},
				"x-user-agent":  {"connect-es/2.1.1"},
				"Origin":        {"https://grok.com"},
				"Referer":       {"https://grok.com/?_s=usage"},
				"Accept":        {"*/*"},
				"Cookie":        {""},
			},
		})
		if err != nil {
			billingErr = err
		} else {
			if grpcStatus := xaiHeaderValue(billingResp.Headers, "grpc-status"); grpcStatus != "" && grpcStatus != "0" {
				billingErr = fmt.Errorf("xAI quota RPC status %s: %s", grpcStatus, xaiHeaderValue(billingResp.Headers, "grpc-message"))
			} else {
				snapshot, parseErr := parseXAIQuotaResponse(billingResp.Body)
				if parseErr != nil {
					billingErr = parseErr
				} else {
					used := clampPercent(snapshot.UsedPercent)
					remaining := clampPercent(100 - used)
					base.Windows = append(base.Windows, quotaWindow{
						ID:               "weekly",
						Label:            "Weekly SuperGrok",
						UsedPercent:      floatPtr(used),
						RemainingPercent: floatPtr(remaining),
						ResetAt:          snapshot.ResetAt,
					})
					for _, product := range snapshot.Products {
						base.Metrics = append(base.Metrics, quotaMetric{
							Key:    "product_" + slugifyWindowID(product.Label) + "_used_percent",
							Label:  product.Label + " Used",
							Value:  clampPercent(product.UsedPercent),
							Unit:   "percent",
							Format: "percent",
						})
					}
				}
			}
		}
	}

	apiBaseURL := xaiAPIBaseURL
	if customBase := firstNonEmpty(entry.BaseURL, lookupString(doc, "base_url")); customBase != "" {
		if validated, validateErr := validateHTTPURL("xai-base-url", customBase, false); validateErr == nil {
			apiBaseURL = strings.TrimRight(validated, "/")
		}
	}
	probeCtx, cancelProbe := context.WithTimeout(ctx, cfg.RequestTimeout)
	apiResp, probeErr := host.doHTTP(probeCtx, hostHTTPRequest{
		Method: http.MethodGet,
		URL:    strings.TrimRight(apiBaseURL, "/") + "/models",
		Headers: map[string][]string{
			"Authorization": {"Bearer " + token},
			"Accept":        {"application/json"},
		},
	})
	cancelProbe()
	if probeErr == nil {
		apiWindow, metrics := parseXAIRateLimit(apiResp.Headers)
		base.Metrics = append(base.Metrics, metrics...)
		if apiWindow != nil {
			base.Windows = append(base.Windows, *apiWindow)
		}
	}

	if billingErr != nil && len(base.Windows) == 0 {
		return withFetchError(base, billingErr)
	}
	if billingErr != nil {
		base.Error = xaiQuotaError("subscription_quota_unavailable", billingErr)
	}
	now := time.Now().UTC()
	base.FetchedAt = &now
	base.Status = statusFromWindowsAndMetrics(base.Windows, base.Metrics)
	return base
}

func xaiQuotaError(code string, err error) *quotaErrorOut {
	if err == nil {
		err = fmt.Errorf("xAI quota request failed")
	}
	result := &quotaErrorOut{Code: code, Message: sanitizeErrorMessage(err.Error())}
	if upstream, ok := err.(upstreamError); ok {
		result.UpstreamStatus = upstream.Status
	}
	return result
}

func parseXAIQuotaResponse(data []byte) (xaiQuotaSnapshot, error) {
	if grpcStatus := xaiGRPCWebTrailerValue(data, "grpc-status"); grpcStatus != "" && grpcStatus != "0" {
		return xaiQuotaSnapshot{}, fmt.Errorf("xAI quota RPC status %s: %s", grpcStatus, xaiGRPCWebTrailerValue(data, "grpc-message"))
	}
	payloads, framed := xaiGRPCWebDataFrames(data)
	if !framed && len(payloads) == 0 && xaiLooksLikeProtobuf(data) {
		payloads = [][]byte{data}
	}
	if len(payloads) == 0 || xaiAllEmpty(payloads) {
		return xaiQuotaSnapshot{}, nil
	}

	var fallback xaiQuotaSnapshot
	var used *float64
	var sawStructured bool
	var sawQuotaValue bool
	for _, payload := range payloads {
		if parsed, ok := parseXAIQuotaConfig(payload); ok {
			return parsed, nil
		}
		if xaiCreditsConfigShell(payload) {
			sawStructured = true
		}

		scan := scanXAIProto(payload, 0, nil)
		if used == nil {
			for _, field := range scan.fixed32 {
				if len(field.path) > 0 && field.path[len(field.path)-1] == 1 && field.value >= 0 && field.value <= 100 && !math.IsNaN(float64(field.value)) && !math.IsInf(float64(field.value), 0) {
					value := float64(field.value)
					used = &value
					sawQuotaValue = true
					break
				}
			}
		}

		epochs := make([]xaiEpochField, 0)
		for _, field := range scan.varints {
			if field.value < 1_700_000_000 || field.value > 2_100_000_000 {
				continue
			}
			epochs = append(epochs, xaiEpochField{path: field.path, value: time.Unix(int64(field.value), 0).UTC()})
		}
		if fallback.ResetAt == nil {
			fallback.ResetAt = xaiSelectResetTime(epochs)
		}
		if fallback.PeriodStartAt == nil {
			fallback.PeriodStartAt = xaiSelectPeriodStart(epochs)
		}
	}
	if used != nil {
		fallback.UsedPercent = *used
	}
	if sawStructured || sawQuotaValue || fallback.ResetAt != nil || fallback.PeriodStartAt != nil {
		return fallback, nil
	}
	return xaiQuotaSnapshot{}, fmt.Errorf("invalid xAI quota response")
}

func xaiAllEmpty(payloads [][]byte) bool {
	for _, payload := range payloads {
		if len(payload) > 0 {
			return false
		}
	}
	return true
}

func parseXAIQuotaConfig(payload []byte) (xaiQuotaSnapshot, bool) {
	key, index, ok := xaiReadVarint(payload, 0)
	if !ok || key>>3 != 1 || key&7 != 2 {
		return xaiQuotaSnapshot{}, false
	}
	length, next, ok := xaiReadVarint(payload, index)
	if !ok {
		return xaiQuotaSnapshot{}, false
	}
	index = next
	end := index + int(length)
	if end < index || end > len(payload) {
		return xaiQuotaSnapshot{}, false
	}

	result := xaiQuotaSnapshot{}
	inner := payload[index:end]
	for index = 0; index < len(inner); {
		fieldKey, next, ok := xaiReadVarint(inner, index)
		if !ok {
			return xaiQuotaSnapshot{}, false
		}
		index = next
		field := fieldKey >> 3
		wire := fieldKey & 7
		switch {
		case field == 1 && wire == 5:
			if index+4 > len(inner) {
				return xaiQuotaSnapshot{}, false
			}
			result.UsedPercent = float64(math.Float32frombits(binary.LittleEndian.Uint32(inner[index : index+4])))
			index += 4
		case (field == 4 || field == 5) && wire == 2:
			value, next, ok := xaiReadBytes(inner, index)
			if !ok {
				return xaiQuotaSnapshot{}, false
			}
			index = next
			if field == 4 {
				result.PeriodStartAt = parseXAITimestamp(value)
			} else {
				result.ResetAt = parseXAITimestamp(value)
			}
		case field == 7 && wire == 2:
			value, next, ok := xaiReadBytes(inner, index)
			if !ok {
				return xaiQuotaSnapshot{}, false
			}
			index = next
			if product, ok := parseXAIProduct(value); ok {
				result.Products = append(result.Products, product)
			}
		default:
			var ok bool
			index, ok = xaiSkipField(inner, index, wire)
			if !ok {
				return xaiQuotaSnapshot{}, false
			}
		}
	}
	return result, true
}

func parseXAIProduct(data []byte) (xaiQuotaProduct, bool) {
	var result xaiQuotaProduct
	var haveID bool
	for index := 0; index < len(data); {
		key, next, ok := xaiReadVarint(data, index)
		if !ok {
			return xaiQuotaProduct{}, false
		}
		index = next
		field := key >> 3
		wire := key & 7
		switch {
		case field == 1 && wire == 0:
			value, next, ok := xaiReadVarint(data, index)
			if !ok {
				return xaiQuotaProduct{}, false
			}
			index = next
			result.Label = xaiProductLabel(uint32(value))
			haveID = true
		case field == 2 && wire == 5:
			if index+4 > len(data) {
				return xaiQuotaProduct{}, false
			}
			result.UsedPercent = float64(math.Float32frombits(binary.LittleEndian.Uint32(data[index : index+4])))
			index += 4
		default:
			var ok bool
			index, ok = xaiSkipField(data, index, wire)
			if !ok {
				return xaiQuotaProduct{}, false
			}
		}
	}
	return result, haveID
}

func parseXAITimestamp(data []byte) *time.Time {
	var seconds int64
	var nanos int64
	var haveSeconds bool
	for index := 0; index < len(data); {
		key, next, ok := xaiReadVarint(data, index)
		if !ok {
			return nil
		}
		index = next
		field := key >> 3
		wire := key & 7
		if wire == 0 && (field == 1 || field == 2) {
			value, next, ok := xaiReadVarint(data, index)
			if !ok {
				return nil
			}
			index = next
			if field == 1 {
				seconds = int64(value)
				haveSeconds = true
			} else {
				nanos = int64(value)
			}
			continue
		}
		nextIndex, skipOK := xaiSkipField(data, index, wire)
		if !skipOK {
			return nil
		}
		index = nextIndex
	}
	if !haveSeconds || nanos < 0 || nanos >= int64(time.Second) {
		return nil
	}
	value := time.Unix(seconds, nanos).UTC()
	return &value
}

func xaiCreditsConfigShell(data []byte) bool {
	key, _, ok := xaiReadVarint(data, 0)
	return ok && key>>3 == 1 && key&7 == 2
}

type xaiEpochField struct {
	path  []uint64
	value time.Time
}

func xaiSelectResetTime(fields []xaiEpochField) *time.Time {
	for _, field := range fields {
		if xaiSamePath(field.path, []uint64{1, 5, 1}) {
			value := field.value
			return &value
		}
	}
	now := time.Now().UTC()
	var future *time.Time
	for _, field := range fields {
		if field.value.After(now) && (future == nil || field.value.Before(*future)) {
			value := field.value
			future = &value
		}
	}
	if future != nil {
		return future
	}
	if len(fields) > 0 {
		value := fields[len(fields)-1].value
		return &value
	}
	return nil
}

func xaiSelectPeriodStart(fields []xaiEpochField) *time.Time {
	for _, field := range fields {
		if xaiSamePath(field.path, []uint64{1, 4, 1}) {
			value := field.value
			return &value
		}
	}
	if len(fields) > 0 {
		value := fields[0].value
		return &value
	}
	return nil
}

func xaiSamePath(left, right []uint64) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

type xaiFixed32Field struct {
	path  []uint64
	value float32
}

type xaiVarintField struct {
	path  []uint64
	value uint64
}

type xaiProtoScan struct {
	fixed32 []xaiFixed32Field
	varints []xaiVarintField
}

func scanXAIProto(data []byte, depth int, path []uint64) xaiProtoScan {
	result := xaiProtoScan{}
	for index := 0; index < len(data); {
		start := index
		key, next, ok := xaiReadVarint(data, index)
		if !ok || key == 0 {
			index = start + 1
			continue
		}
		index = next
		field := key >> 3
		wire := key & 7
		fieldPath := append(append([]uint64(nil), path...), field)
		switch wire {
		case 0:
			value, next, ok := xaiReadVarint(data, index)
			if !ok {
				index = start + 1
				continue
			}
			result.varints = append(result.varints, xaiVarintField{path: fieldPath, value: value})
			index = next
		case 1:
			if index+8 > len(data) {
				return result
			}
			index += 8
		case 2:
			value, next, ok := xaiReadBytes(data, index)
			if !ok {
				index = start + 1
				continue
			}
			index = next
			if depth < 4 {
				nested := scanXAIProto(value, depth+1, fieldPath)
				result.fixed32 = append(result.fixed32, nested.fixed32...)
				result.varints = append(result.varints, nested.varints...)
			}
		case 5:
			if index+4 > len(data) {
				return result
			}
			bits := binary.LittleEndian.Uint32(data[index : index+4])
			result.fixed32 = append(result.fixed32, xaiFixed32Field{path: fieldPath, value: math.Float32frombits(bits)})
			index += 4
		default:
			index = start + 1
		}
	}
	return result
}

func xaiReadVarint(data []byte, index int) (uint64, int, bool) {
	var value uint64
	for shift := uint(0); index < len(data) && shift < 64; shift += 7 {
		byteValue := data[index]
		index++
		value |= uint64(byteValue&0x7f) << shift
		if byteValue&0x80 == 0 {
			return value, index, true
		}
	}
	return 0, index, false
}

func xaiReadBytes(data []byte, index int) ([]byte, int, bool) {
	length, next, ok := xaiReadVarint(data, index)
	if !ok {
		return nil, index, false
	}
	end := next + int(length)
	if end < next || end > len(data) {
		return nil, index, false
	}
	return data[next:end], end, true
}

func xaiSkipField(data []byte, index int, wire uint64) (int, bool) {
	switch wire {
	case 0:
		_, next, ok := xaiReadVarint(data, index)
		return next, ok
	case 1:
		if index+8 > len(data) {
			return index, false
		}
		return index + 8, true
	case 2:
		_, next, ok := xaiReadBytes(data, index)
		return next, ok
	case 5:
		if index+4 > len(data) {
			return index, false
		}
		return index + 4, true
	default:
		return index, false
	}
}

func xaiGRPCWebDataFrames(data []byte) ([][]byte, bool) {
	if len(data) == 0 {
		return nil, true
	}
	frames := make([][]byte, 0)
	for index := 0; index < len(data); {
		if len(data)-index < 5 {
			return nil, false
		}
		flags := data[index]
		length := int(binary.BigEndian.Uint32(data[index+1 : index+5]))
		start := index + 5
		end := start + length
		if end < start || end > len(data) {
			return nil, false
		}
		if flags&0x80 == 0 {
			frames = append(frames, data[start:end])
		}
		index = end
	}
	return frames, true
}

func xaiGRPCWebTrailerValue(data []byte, target string) string {
	for index := 0; index < len(data); {
		if len(data)-index < 5 {
			return ""
		}
		flags := data[index]
		length := int(binary.BigEndian.Uint32(data[index+1 : index+5]))
		start := index + 5
		end := start + length
		if end < start || end > len(data) {
			return ""
		}
		if flags&0x80 != 0 {
			for _, line := range strings.FieldsFunc(string(data[start:end]), func(r rune) bool { return r == '\n' || r == '\r' }) {
				key, value, found := strings.Cut(line, ":")
				if found && strings.EqualFold(strings.TrimSpace(key), target) {
					return strings.TrimSpace(value)
				}
			}
		}
		index = end
	}
	return ""
}

func xaiLooksLikeProtobuf(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	field := data[0] >> 3
	wire := data[0] & 7
	return field > 0 && (wire == 0 || wire == 1 || wire == 2 || wire == 5)
}

func xaiProductLabel(id uint32) string {
	switch id {
	case 1:
		return "API"
	case 2:
		return "Grok Build"
	case 4:
		return "Other"
	default:
		return fmt.Sprintf("Product %d", id)
	}
}

func parseXAIRateLimit(headers map[string][]string) (*quotaWindow, []quotaMetric) {
	limit := xaiHeaderNumber(headers, "x-ratelimit-limit-requests", "x-rate-limit-limit", "x-ratelimit-limit")
	remaining := xaiHeaderNumber(headers, "x-ratelimit-remaining-requests", "x-rate-limit-remaining", "x-ratelimit-remaining")
	metrics := make([]quotaMetric, 0, 2)
	if limit != nil {
		metrics = append(metrics, quotaMetric{Key: "api_requests_limit", Label: "API Request Limit", Value: *limit, Unit: "requests", Format: "number"})
	}
	if remaining != nil {
		metrics = append(metrics, quotaMetric{Key: "api_requests_remaining", Label: "API Requests Remaining", Value: *remaining, Unit: "requests", Format: "number"})
	}
	if limit == nil || remaining == nil || *limit <= 0 || *remaining < 0 {
		return nil, metrics
	}
	rem := math.Min(*remaining, *limit)
	remainingPercent := clampPercent(rem / *limit * 100)
	usedPercent := clampPercent(100 - remainingPercent)
	description := fmt.Sprintf("%.0f remaining of %.0f requests", rem, *limit)
	window := quotaWindow{
		ID:               "api_requests",
		Label:            "API Request Rate",
		UsedPercent:      floatPtr(usedPercent),
		RemainingPercent: floatPtr(remainingPercent),
		ResetAt:          xaiRateLimitReset(headers),
		Description:      description,
	}
	return &window, metrics
}

func xaiRateLimitReset(headers map[string][]string) *time.Time {
	value := firstNonEmpty(
		xaiHeaderValue(headers, "x-ratelimit-reset-requests"),
		xaiHeaderValue(headers, "x-rate-limit-reset"),
		xaiHeaderValue(headers, "x-ratelimit-reset"),
	)
	if value == "" {
		return nil
	}
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		utc := parsed.UTC()
		return &utc
	}
	seconds, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
		return nil
	}
	if seconds > 1e9 {
		unix := time.Unix(int64(seconds), 0).UTC()
		return &unix
	}
	reset := time.Now().UTC().Add(time.Duration(seconds * float64(time.Second)))
	return &reset
}

func xaiHeaderNumber(headers map[string][]string, names ...string) *float64 {
	value := xaiHeaderValue(headers, names...)
	if value == "" {
		return nil
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return nil
	}
	return &parsed
}

func xaiHeaderValue(headers map[string][]string, names ...string) string {
	for _, name := range names {
		for key, values := range headers {
			if strings.EqualFold(key, name) && len(values) > 0 {
				return strings.TrimSpace(values[len(values)-1])
			}
		}
	}
	return ""
}
