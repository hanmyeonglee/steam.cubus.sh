package mcp

import (
	"encoding/json"
	"math"
	"sync"
	"time"
)

const (
	DefaultGlobalRatePerSec = 120.0
	DefaultGlobalBurst      = 240
)

// ToolCosts defines per-tool cost weights for the global MCP rate limiter.
var ToolCosts = map[string]int{
	"search_titles":         5,
	"find_similar_titles":   2,
	"get_title_details":     1,
	"inspect_title_visuals": 1,
	"get_catalog_stats":     1,
}

// CostForTool returns the global rate-limit cost weight for a named MCP tool.
func CostForTool(name string) int {
	if c, ok := ToolCosts[name]; ok && c > 0 {
		return c
	}
	return 1
}

// CostForRequest inspects a parsed JSON-RPC request and returns its rate-limit cost.
func CostForRequest(req rpcRequest) int {
	if req.Method != "tools/call" || len(req.Params) == 0 {
		return 1
	}
	var p struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
		return 1
	}
	return CostForTool(p.Name)
}

// RateLimitStatus summarizes current global token-bucket utilization for public health reporting.
type RateLimitStatus struct {
	Scope          string         `json:"scope"`
	LoadState      string         `json:"load_state"`
	Capacity       int            `json:"capacity"`
	RefillPerSec   float64        `json:"refill_per_sec"`
	Available      float64        `json:"available"`
	UtilizationPct int            `json:"utilization_pct"`
	TotalAllowed   uint64         `json:"total_allowed"`
	TotalRejected  uint64         `json:"total_rejected"`
	ToolCosts      map[string]int `json:"tool_costs"`
}

// HealthSnapshot exposes non-sensitive MCP runtime status for the public status page.
type HealthSnapshot struct {
	AllowAnonymous bool            `json:"allow_anonymous"`
	RateLimit      RateLimitStatus `json:"rate_limit"`
}

// GlobalCostLimiter is a single concurrency-safe token bucket shared across all MCP callers.
type GlobalCostLimiter struct {
	mu            sync.Mutex
	capacity      float64
	refillPerSec  float64
	tokens        float64
	lastTS        time.Time
	nowFn         func() time.Time
	totalAllowed  uint64
	totalRejected uint64
}

func NewGlobalCostLimiter(refillPerSec float64, burst int, nowFn func() time.Time) *GlobalCostLimiter {
	if refillPerSec <= 0 {
		refillPerSec = DefaultGlobalRatePerSec
	}
	if burst < 1 {
		burst = DefaultGlobalBurst
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &GlobalCostLimiter{
		capacity:     float64(burst),
		refillPerSec: refillPerSec,
		tokens:       float64(burst),
		lastTS:       nowFn(),
		nowFn:        nowFn,
	}
}

func (l *GlobalCostLimiter) refillLocked(now time.Time) {
	elapsed := now.Sub(l.lastTS).Seconds()
	if elapsed > 0 {
		l.tokens = math.Min(l.capacity, l.tokens+elapsed*l.refillPerSec)
		l.lastTS = now
	}
}

// Capacity returns the maximum burst capacity of the global bucket.
func (l *GlobalCostLimiter) Capacity() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return int(l.capacity)
}

// PeekAvailable returns the current whole-token budget without consuming tokens.
func (l *GlobalCostLimiter) PeekAvailable() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refillLocked(l.nowFn())
	return int(math.Floor(l.tokens))
}

// RejectIfSaturated atomically rejects if fewer than 1 token is available without draining when >= 1.
func (l *GlobalCostLimiter) RejectIfSaturated() (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refillLocked(l.nowFn())
	if l.tokens >= 1.0 {
		return false, 0
	}
	l.totalRejected++
	deficit := 1.0 - l.tokens
	return true, max(1, int(math.Ceil(deficit/l.refillPerSec)))
}

// Allow attempts to consume cost units from the global bucket, returning (allowed, retryAfterSeconds).
func (l *GlobalCostLimiter) Allow(cost int) (bool, int) {
	if cost < 1 {
		cost = 1
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.nowFn()
	l.refillLocked(now)

	need := float64(cost)
	if l.tokens >= need {
		l.tokens -= need
		l.totalAllowed++
		return true, 0
	}
	l.totalRejected++
	deficit := need - l.tokens
	retryAfter := max(1, int(math.Ceil(deficit/l.refillPerSec)))
	return false, retryAfter
}

// Snapshot returns a thread-safe point-in-time view of global bucket health.
func (l *GlobalCostLimiter) Snapshot() RateLimitStatus {
	l.mu.Lock()
	l.refillLocked(l.nowFn())
	avail := l.tokens
	capVal := l.capacity
	refill := l.refillPerSec
	allowed := l.totalAllowed
	rejected := l.totalRejected
	l.mu.Unlock()

	usedRatio := 0.0
	if capVal > 0 {
		usedRatio = math.Max(0, math.Min(1, (capVal-avail)/capVal))
	}
	utilPct := int(math.Round(usedRatio * 100))
	loadState := "healthy"
	if utilPct >= 85 {
		loadState = "saturated"
	} else if utilPct >= 50 {
		loadState = "busy"
	}

	costs := make(map[string]int, len(ToolCosts))
	for k, v := range ToolCosts {
		costs[k] = v
	}

	return RateLimitStatus{
		Scope:          "global_cost",
		LoadState:      loadState,
		Capacity:       int(capVal),
		RefillPerSec:   refill,
		Available:      math.Round(avail*10) / 10,
		UtilizationPct: utilPct,
		TotalAllowed:   allowed,
		TotalRejected:  rejected,
		ToolCosts:      costs,
	}
}
