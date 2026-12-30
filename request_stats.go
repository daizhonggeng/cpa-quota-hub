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
		// Older hosts may omit all telemetry. Do not turn missing data into idle accounts.
		if entry.Success == 0 && entry.Failed == 0 && len(entry.RecentRequests) == 0 {
			continue
		}
		key := requestStatsKey{normalizedChannel(entry), entry.AuthIndex}
		samples[key] = &accountRequestStats{
			FetchedAt:      now,
			Success:        entry.Success,
			Failed:         entry.Failed,
			RecentRequests: entry.RecentRequests,
		}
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
