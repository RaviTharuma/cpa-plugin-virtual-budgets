package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

const pluginName = "virtual-budgets"

type modelPricing struct {
	InputPer1M      float64 `yaml:"input_per_1m"`
	OutputPer1M     float64 `yaml:"output_per_1m"`
	CacheReadPer1M  float64 `yaml:"cache_read_per_1m"`
	CacheWritePer1M float64 `yaml:"cache_write_per_1m"`
}

type tokenPolicy struct {
	Name            string   `yaml:"name"`
	Key             string   `yaml:"key"`
	TotalBudgetUSD  float64  `yaml:"total_budget_usd"`
	DailyBudgetUSD  float64  `yaml:"daily_budget_usd"`
	MonthlyBudgetUSD float64 `yaml:"monthly_budget_usd"`
	MaxConcurrency  int      `yaml:"max_concurrency"`
	RPM             int      `yaml:"rpm"`
	AllowedModels   []string `yaml:"allowed_models"`
	DeniedModels    []string `yaml:"denied_models"`
	AllowedChannels []string `yaml:"allowed_channels"`
}

type pluginConfig struct {
	Exclusive bool                    `yaml:"exclusive"`
	Tokens    []tokenPolicy           `yaml:"tokens"`
	Pricing   map[string]modelPricing `yaml:"pricing"`
}

func parseConfig(raw []byte) (pluginConfig, error) {
	cfg := pluginConfig{
		Pricing: make(map[string]modelPricing),
	}
	if len(strings.TrimSpace(string(raw))) > 0 {
		if errUnmarshal := yaml.Unmarshal(raw, &cfg); errUnmarshal != nil {
			return pluginConfig{}, fmt.Errorf("parse virtual-budgets config: %w", errUnmarshal)
		}
	}
	for i := range cfg.Tokens {
		if strings.TrimSpace(cfg.Tokens[i].Key) == "" {
			return pluginConfig{}, fmt.Errorf("tokens[%d].key is required", i)
		}
	}
	return cfg, nil
}

type tokenState struct {
	policy        tokenPolicy
	totalUSD      float64
	dailyUSD      float64
	monthlyUSD    float64
	dayKey        string
	monthKey      string
	inFlight      int
	rpmTimestamps []time.Time
}

type budgetSnapshot struct {
	Name           string  `json:"name"`
	TotalUSD       float64 `json:"total_usd"`
	DailyUSD       float64 `json:"daily_usd"`
	MonthlyUSD     float64 `json:"monthly_usd"`
	TotalBudgetUSD float64 `json:"total_budget_usd"`
	DailyBudgetUSD float64 `json:"daily_budget_usd"`
	InFlight       int     `json:"in_flight"`
}

type budgetManager struct {
	cfg     pluginConfig
	nowFunc func() time.Time

	mu     sync.Mutex
	tokens map[string]*tokenState
}

func newBudgetManager(cfg pluginConfig) *budgetManager {
	m := &budgetManager{
		cfg:     cfg,
		nowFunc: time.Now,
		tokens:  make(map[string]*tokenState, len(cfg.Tokens)),
	}
	for _, tp := range cfg.Tokens {
		m.tokens[hashKey(tp.Key)] = &tokenState{policy: tp}
	}
	return m
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(key)))
	return hex.EncodeToString(sum[:])
}

func extractBearerOrAPIKey(headers http.Header) string {
	if auth := strings.TrimSpace(headers.Get("Authorization")); auth != "" {
		if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
			return strings.TrimSpace(auth[7:])
		}
		return auth
	}
	for _, h := range []string{"X-Api-Key", "X-Goog-Api-Key", "Api-Key"} {
		if v := strings.TrimSpace(headers.Get(h)); v != "" {
			return v
		}
	}
	return ""
}

func modelAllowed(model string, allowed, denied []string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	for _, pat := range denied {
		if matchPattern(m, pat) {
			return false
		}
	}
	if len(allowed) == 0 {
		return true
	}
	for _, pat := range allowed {
		if matchPattern(m, pat) {
			return true
		}
	}
	return false
}

func matchPattern(value, pattern string) bool {
	p := strings.ToLower(strings.TrimSpace(pattern))
	if p == "" {
		return false
	}
	if strings.HasSuffix(p, "*") {
		return strings.HasPrefix(value, strings.TrimSuffix(p, "*"))
	}
	return value == p
}

func (m *budgetManager) rollWindows(st *tokenState, now time.Time) {
	dk := now.UTC().Format("2006-01-02")
	mk := now.UTC().Format("2006-01")
	if st.dayKey != dk {
		st.dayKey = dk
		st.dailyUSD = 0
	}
	if st.monthKey != mk {
		st.monthKey = mk
		st.monthlyUSD = 0
	}
	cutoff := now.Add(-time.Minute)
	keep := 0
	for keep < len(st.rpmTimestamps) && st.rpmTimestamps[keep].Before(cutoff) {
		keep++
	}
	if keep > 0 {
		st.rpmTimestamps = append([]time.Time(nil), st.rpmTimestamps[keep:]...)
	}
}

func (m *budgetManager) authorize(key, model, channel string) (bool, int, string, string) {
	hk := hashKey(key)
	now := m.nowFunc()
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.tokens[hk]
	if !ok {
		return false, http.StatusUnauthorized, "invalid virtual api key", ""
	}
	m.rollWindows(st, now)
	if model != "" && !modelAllowed(model, st.policy.AllowedModels, st.policy.DeniedModels) {
		return false, http.StatusForbidden, "model not allowed for this token", st.policy.Name
	}
	if channel != "" && len(st.policy.AllowedChannels) > 0 && !modelAllowed(channel, st.policy.AllowedChannels, nil) {
		return false, http.StatusForbidden, "channel not allowed for this token", st.policy.Name
	}
	if st.policy.TotalBudgetUSD > 0 && st.totalUSD >= st.policy.TotalBudgetUSD {
		return false, http.StatusPaymentRequired, "total token budget exceeded", st.policy.Name
	}
	if st.policy.DailyBudgetUSD > 0 && st.dailyUSD >= st.policy.DailyBudgetUSD {
		return false, http.StatusTooManyRequests, "daily token budget exceeded", st.policy.Name
	}
	if st.policy.MonthlyBudgetUSD > 0 && st.monthlyUSD >= st.policy.MonthlyBudgetUSD {
		return false, http.StatusTooManyRequests, "monthly token budget exceeded", st.policy.Name
	}
	if st.policy.MaxConcurrency > 0 && st.inFlight >= st.policy.MaxConcurrency {
		return false, http.StatusTooManyRequests, "concurrency limit exceeded", st.policy.Name
	}
	if st.policy.RPM > 0 && len(st.rpmTimestamps) >= st.policy.RPM {
		return false, http.StatusTooManyRequests, "rpm limit exceeded", st.policy.Name
	}
	st.inFlight++
	st.rpmTimestamps = append(st.rpmTimestamps, now)
	return true, http.StatusOK, "", st.policy.Name
}

func (m *budgetManager) release(key string) {
	hk := hashKey(key)
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.tokens[hk]; ok && st.inFlight > 0 {
		st.inFlight--
	}
}

func (m *budgetManager) recordCost(key, model string, inputTok, outputTok, cacheReadTok, cacheWriteTok int64) float64 {
	p, ok := m.cfg.Pricing[strings.ToLower(strings.TrimSpace(model))]
	if !ok {
		return 0
	}
	cost := (float64(inputTok)*p.InputPer1M +
		float64(outputTok)*p.OutputPer1M +
		float64(cacheReadTok)*p.CacheReadPer1M +
		float64(cacheWriteTok)*p.CacheWritePer1M) / 1_000_000.0
	if cost <= 0 {
		return 0
	}
	hk := hashKey(key)
	now := m.nowFunc()
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, exists := m.tokens[hk]; exists {
		m.rollWindows(st, now)
		st.totalUSD += cost
		st.dailyUSD += cost
		st.monthlyUSD += cost
	}
	return cost
}

func (m *budgetManager) snapshots() []budgetSnapshot {
	now := m.nowFunc()
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]budgetSnapshot, 0, len(m.tokens))
	for _, st := range m.tokens {
		m.rollWindows(st, now)
		out = append(out, budgetSnapshot{
			Name:           st.policy.Name,
			TotalUSD:       st.totalUSD,
			DailyUSD:       st.dailyUSD,
			MonthlyUSD:     st.monthlyUSD,
			TotalBudgetUSD: st.policy.TotalBudgetUSD,
			DailyBudgetUSD: st.policy.DailyBudgetUSD,
			InFlight:       st.inFlight,
		})
	}
	return out
}
