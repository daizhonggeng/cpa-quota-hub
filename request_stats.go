package main

import (
	"context"
	"sync"
	"time"
)

const requestStatsTTL = 30 * time.Second

// Keep the host's bucket labels and order, including idle (zero-count) buckets.
type recentRequest struct {
	Time    string `json:"time"`
	Success int64  `json:"success"`
	Failed  int64  `json:"failed"`
}

type accountRequestStats struct {
	FetchedAt      time.Time       `json:"fetched_at"`
	Success        int64           `json:"success"`
	Failed         int64           `json:"failed"`
	RecentRequests []recentRequest `json:"recent_requests,omitempty"`
}

type requestStatsKey struct {
	channel   string
	authIndex string
}

// One cache per quota snapshot. Readers keep immutable samples, never host entries.
type requestStatsCache struct {
	mu       sync.Mutex
	nextRead time.Time
	samples  map[requestStatsKey]*accountRequestStats
}

func sampleRequests(entries []hostAuthFileEntry, now time.Time) map[requestStatsKey]*accountRequestStats {
	samples := make(map[requestStatsKey]*accountRequestStats, len(entries))
	for _, entry := range entries {
		if isNoiseCredential(entry) {
			continue
		}
		// Older hosts may omit telemetry. Explicit zero counters indicate an idle account.
		if entry.Success == nil && entry.Failed == nil && len(entry.RecentRequests) == 0 {
			continue
		}
		stats := &accountRequestStats{
			FetchedAt:      now,
			RecentRequests: entry.RecentRequests,
		}
		if entry.Success != nil {
			stats.Success = *entry.Success
		}
		if entry.Failed != nil {
			stats.Failed = *entry.Failed
		}
		key := requestStatsKey{normalizedChannel(entry), entry.AuthIndex}
		samples[key] = stats
	}
	return samples
}

func (c *requestStatsCache) read(host hostClient, now time.Time) map[requestStatsKey]*accountRequestStats {
	// This lock is independent of pluginRuntime.mu: ordinary quota hits never wait for a stats read.
	c.mu.Lock()
	defer c.mu.Unlock()
	if !now.Before(c.nextRead) {
		entries, err := host.listAuth(context.Background())
		c.nextRead = now.Add(requestStatsTTL)
		c.samples = nil
		if err == nil {
			c.samples = sampleRequests(entries, now)
		}
	}
	return c.samples
}
