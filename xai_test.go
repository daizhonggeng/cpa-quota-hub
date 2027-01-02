package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"testing"
	"time"
)

func TestParseXAIQuotaResponse(t *testing.T) {
	periodStart := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	resetAt := time.Date(2027, 1, 8, 0, 0, 0, 0, time.UTC).Unix()
	inner := []byte{0x0d}
	inner = append(inner, float32Bytes(72)...)
	inner = append(inner, 0x22)
	inner = append(inner, xaiTestVarint(uint64(len(xaiTestTimestamp(periodStart))))...)
	inner = append(inner, xaiTestTimestamp(periodStart)...)
	inner = append(inner, 0x2a)
	inner = append(inner, xaiTestVarint(uint64(len(xaiTestTimestamp(resetAt))))...)
	inner = append(inner, xaiTestTimestamp(resetAt)...)
	inner = append(inner, 0x3a)
	product := []byte{0x08}
	product = append(product, xaiTestVarint(1)...)
	product = append(product, 0x15)
	product = append(product, float32Bytes(50)...)
	inner = append(inner, xaiTestVarint(uint64(len(product)))...)
	inner = append(inner, product...)
	payload := []byte{0x0a}
	payload = append(payload, xaiTestVarint(uint64(len(inner)))...)
	payload = append(payload, inner...)
	data := xaiTestGRPCFrame(payload)

	parsed, err := parseXAIQuotaResponse(data)
	if err != nil {
		t.Fatalf("parseXAIQuotaResponse failed: %v", err)
	}
	if parsed.UsedPercent != 72 {
		t.Fatalf("expected 72%% used, got %v", parsed.UsedPercent)
	}
	if parsed.ResetAt == nil || !parsed.ResetAt.Equal(time.Unix(resetAt, 0).UTC()) {
		t.Fatalf("unexpected reset time: %v", parsed.ResetAt)
	}
	if len(parsed.Products) != 1 || parsed.Products[0].Label != "API" || parsed.Products[0].UsedPercent != 50 {
		t.Fatalf("unexpected product usage: %+v", parsed.Products)
	}
}

func TestParseXAIQuotaResponseRejectsGRPCError(t *testing.T) {
	data := xaiTestGRPCFrame(nil)
	trailer := []byte("grpc-status:7\r\ngrpc-message:Permission%20denied\r\n")
	data = append(data, 0x80)
	length := make([]byte, 4)
	binary.BigEndian.PutUint32(length, uint32(len(trailer)))
	data = append(data, length...)
	data = append(data, trailer...)

	if _, err := parseXAIQuotaResponse(data); err == nil {
		t.Fatal("expected gRPC quota error")
	}
}

func TestParseXAIRateLimit(t *testing.T) {
	window, metrics := parseXAIRateLimit(map[string][]string{
		"X-RateLimit-Limit-Requests":     {"480"},
		"X-RateLimit-Remaining-Requests": {"360"},
		"X-RateLimit-Reset":              {"2027-01-02T12:00:00Z"},
	})
	if window == nil {
		t.Fatal("expected API rate-limit window")
	}
	if *window.RemainingPercent != 75 || *window.UsedPercent != 25 {
		t.Fatalf("unexpected API rate-limit percentages: %+v", window)
	}
	if window.ResetAt == nil || !window.ResetAt.Equal(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("unexpected API rate-limit reset: %v", window.ResetAt)
	}
	if len(metrics) != 2 || metrics[0].Value != 480 || metrics[1].Value != 360 {
		t.Fatalf("unexpected API rate-limit metrics: %+v", metrics)
	}
}

func TestFetchXAIQuotaIncludesSubscriptionAndRateLimitWindows(t *testing.T) {
	inner := []byte{0x0d}
	inner = append(inner, float32Bytes(72)...)
	payload := []byte{0x0a}
	payload = append(payload, xaiTestVarint(uint64(len(inner)))...)
	payload = append(payload, inner...)
	host := &fakeHostClient{
		authJSON: map[string]json.RawMessage{
			"idx-xai-1": json.RawMessage(`{"access_token":"xai-secret-token"}`),
		},
		httpFn: func(req hostHTTPRequest) (hostHTTPResponse, error) {
			switch req.URL {
			case xaiBuildQuotaURL:
				return hostHTTPResponse{StatusCode: http.StatusOK, Body: xaiTestGRPCFrame(payload)}, nil
			case xaiAPIBaseURL + "/models":
				return hostHTTPResponse{
					StatusCode: http.StatusTooManyRequests,
					Headers: map[string][]string{
						"x-ratelimit-limit-requests":     {"480"},
						"x-ratelimit-remaining-requests": {"360"},
					},
				}, nil
			default:
				return hostHTTPResponse{StatusCode: http.StatusNotFound}, nil
			}
		},
	}
	entry := hostAuthFileEntry{AuthIndex: "idx-xai-1", Provider: "xai", Name: "xai.json", Status: "active"}
	result := fetchAccountQuota(context.Background(), scanContext{host: host, cfg: defaultPluginConfig()}, entry, 1)
	if !result.Supported || result.Status != "available" {
		t.Fatalf("unexpected xAI result: %+v", result)
	}
	if len(result.Windows) != 2 {
		t.Fatalf("expected weekly and API windows, got %+v", result.Windows)
	}
	if result.Windows[0].ID != "weekly" || *result.Windows[0].RemainingPercent != 28 {
		t.Fatalf("unexpected weekly window: %+v", result.Windows[0])
	}
	if result.Windows[1].ID != "api_requests" || *result.Windows[1].RemainingPercent != 75 {
		t.Fatalf("unexpected API window: %+v", result.Windows[1])
	}
}

func xaiTestGRPCFrame(payload []byte) []byte {
	frame := []byte{0}
	length := make([]byte, 4)
	binary.BigEndian.PutUint32(length, uint32(len(payload)))
	frame = append(frame, length...)
	return append(frame, payload...)
}

func xaiTestTimestamp(seconds int64) []byte {
	data := []byte{0x08}
	return append(data, xaiTestVarint(uint64(seconds))...)
}

func xaiTestVarint(value uint64) []byte {
	data := make([]byte, 0, 10)
	for {
		byteValue := byte(value & 0x7f)
		value >>= 7
		if value != 0 {
			byteValue |= 0x80
		}
		data = append(data, byteValue)
		if value == 0 {
			return data
		}
	}
}

func float32Bytes(value float32) []byte {
	data := make([]byte, 4)
	binary.LittleEndian.PutUint32(data, math.Float32bits(value))
	return data
}
