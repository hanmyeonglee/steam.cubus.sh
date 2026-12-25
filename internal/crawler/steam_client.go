package crawler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"steam.cubus.sh/internal/config"
)

const (
	DefaultSteamAPIBase          = "https://api.steampowered.com"
	DefaultSteamStoreBase        = "https://store.steampowered.com"
	defaultMaxSteamResponseBytes = 4 << 20  // 4 MiB default
	appListMaxSteamResponseBytes = 32 << 20 // 32 MiB (GetAppList 50k page)
	maxSteamErrorBodyBytes       = 64 << 10 // 64 KiB drain cap on non-200
)

var (
	ErrSteamAPI       = errors.New("steam API error")
	ErrSteamTransient = errors.New("steam transient error")
	ErrSteamRateLimit = errors.New("steam rate limited")
	keyParamRe        = regexp.MustCompile(`(?i)([?&]key=)[^&\s"']+`)
)

// RedactAPIKey strips Steam Web API keys from URLs, logs, and error messages.
func RedactAPIKey(text, apiKey string) string {
	cleaned := keyParamRe.ReplaceAllString(text, "${1}<redacted>")
	if apiKey != "" {
		cleaned = strings.ReplaceAll(cleaned, apiKey, "<redacted>")
	}
	return cleaned
}

// On429Func is invoked whenever Steam returns HTTP 429 so telemetry can be persisted.
type On429Func func(ctx context.Context, occurredAt time.Time) error

// SteamClient talks politely to all 9 Steam Web API & Storefront endpoints.
type SteamClient struct {
	apiBase           string
	storeBase         string
	apiKey            string
	userAgent         string
	maxRetries        int
	httpClient        *http.Client
	StorefrontLimiter *TokenBucketLimiter
	APILimiter        *TokenBucketLimiter
	StorefrontBackoff *BackoffTracker
	APIBackoff        *BackoffTracker
	sleepFn           func(context.Context, time.Duration) error
	on429             On429Func
}

// SteamClientOption customizes a SteamClient (for tests).
type SteamClientOption func(*SteamClient)

func WithSteamHTTPClient(c *http.Client) SteamClientOption {
	return func(sc *SteamClient) { sc.httpClient = c }
}

func WithSteamBases(apiBase, storeBase string) SteamClientOption {
	return func(sc *SteamClient) {
		if apiBase != "" {
			sc.apiBase = strings.TrimRight(apiBase, "/")
		}
		if storeBase != "" {
			sc.storeBase = strings.TrimRight(storeBase, "/")
		}
	}
}

func WithSteamSleepFn(fn func(context.Context, time.Duration) error) SteamClientOption {
	return func(sc *SteamClient) {
		if fn != nil {
			sc.sleepFn = fn
		}
	}
}

func WithSteamMaxRetries(n int) SteamClientOption {
	return func(sc *SteamClient) {
		if n > 0 {
			sc.maxRetries = n
		}
	}
}

func WithSteamLimiters(storefront, api *TokenBucketLimiter, backoff *BackoffTracker) SteamClientOption {
	return func(sc *SteamClient) {
		if storefront != nil {
			sc.StorefrontLimiter = storefront
		}
		if api != nil {
			sc.APILimiter = api
		}
		if backoff != nil {
			sc.StorefrontBackoff = backoff
			sc.APIBackoff = NewBackoffTracker(backoff.baseDelay, backoff.maxDelay, backoff.jitterFn)
		}
	}
}

func WithSteamBackoffs(storefront, api *BackoffTracker) SteamClientOption {
	return func(sc *SteamClient) {
		if storefront != nil {
			sc.StorefrontBackoff = storefront
		}
		if api != nil {
			sc.APIBackoff = api
		}
	}
}

// NewSteamClient builds a SteamClient from Config and optional overrides.
func NewSteamClient(cfg config.Config, on429 On429Func, opts ...SteamClientOption) *SteamClient {
	sc := &SteamClient{
		apiBase:           DefaultSteamAPIBase,
		storeBase:         DefaultSteamStoreBase,
		apiKey:            strings.TrimSpace(cfg.SteamWebAPIKey),
		userAgent:         cfg.SteamUserAgent,
		maxRetries:        4,
		StorefrontLimiter: NewTokenBucketLimiter(cfg.SteamDefaultDelayMS, nil, nil),
		APILimiter:        NewTokenBucketLimiter(cfg.SteamAPIDelayMS, nil, nil),
		StorefrontBackoff: NewBackoffTracker(2*time.Second, cfg.SteamMaxBackoff, nil),
		APIBackoff:        NewBackoffTracker(2*time.Second, cfg.SteamMaxBackoff, nil),
		sleepFn:           sleepContext,
		on429:             on429,
	}
	for _, opt := range opts {
		opt(sc)
	}
	if sc.httpClient == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = nil
		sc.httpClient = &http.Client{
			Timeout:   cfg.SteamRequestTimeout,
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return sc
}

func (c *SteamClient) HasAPIKey() bool {
	return c.apiKey != ""
}

func (c *SteamClient) SetStorefrontDelayMS(delayMS int) {
	c.StorefrontLimiter.SetMinIntervalMS(delayMS)
}

func (c *SteamClient) requireAPIKey() (string, error) {
	if c.apiKey == "" {
		return "", fmt.Errorf("%w: STEAM_WEB_API_KEY is required for Steam Web API endpoints", ErrSteamAPI)
	}
	return c.apiKey, nil
}

func (c *SteamClient) safeText(s string) string {
	return RedactAPIKey(s, c.apiKey)
}

// Snapshot429 returns the latest 429 timestamp and combined 429 count across Storefront and API trackers.
func (c *SteamClient) Snapshot429() (*time.Time, int) {
	sfTS, sfCount := c.StorefrontBackoff.Snapshot()
	apiTS, apiCount := c.APIBackoff.Snapshot()
	var latest *time.Time
	switch {
	case sfTS != nil && apiTS != nil:
		if apiTS.After(*sfTS) {
			latest = apiTS
		} else {
			latest = sfTS
		}
	case sfTS != nil:
		latest = sfTS
	case apiTS != nil:
		latest = apiTS
	}
	return latest, sfCount + apiCount
}

func (c *SteamClient) requestJSON(ctx context.Context, rawURL string, params url.Values, bucket string) (map[string]any, error) {
	return c.requestJSONWithLimit(ctx, rawURL, params, bucket, defaultMaxSteamResponseBytes)
}

func (c *SteamClient) requestJSONWithLimit(ctx context.Context, rawURL string, params url.Values, bucket string, maxBytes int64) (map[string]any, error) {
	limiter := c.StorefrontLimiter
	backoff := c.StorefrontBackoff
	if bucket == "api" {
		limiter = c.APILimiter
		backoff = c.APIBackoff
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxSteamResponseBytes
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid url", ErrSteamAPI)
	}
	if params != nil {
		u.RawQuery = params.Encode()
	}
	fullURL := u.String()
	safeURL := c.safeText(rawURL)

	var lastErr string
	for attempt := range c.maxRetries {
		if err := limiter.Acquire(ctx); err != nil {
			return nil, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
		if err != nil {
			return nil, fmt.Errorf("%w: %s", ErrSteamAPI, c.safeText(err.Error()))
		}
		req.Header.Set("User-Agent", c.userAgent)
		req.Header.Set("Accept", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = c.safeText(err.Error())
			if attempt == c.maxRetries-1 {
				return nil, fmt.Errorf("%w: %w: request failed after %d attempts (%s): %s", ErrSteamAPI, ErrSteamTransient, c.maxRetries, safeURL, lastErr)
			}
			delay := backoff.ComputeDelay(attempt, "")
			if err := c.sleepFn(ctx, delay); err != nil {
				return nil, err
			}
			continue
		}

		status := resp.StatusCode
		retryAfter := resp.Header.Get("Retry-After")

		if status == http.StatusOK {
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
			resp.Body.Close()
			if readErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, fmt.Errorf("%w: %w: failed reading response (%s): %s", ErrSteamAPI, ErrSteamTransient, safeURL, c.safeText(readErr.Error()))
			}
			if int64(len(body)) > maxBytes {
				return nil, fmt.Errorf("%w: response exceeded max size (%s)", ErrSteamAPI, safeURL)
			}
			backoff.RecordSuccess()
			var data map[string]any
			if err := json.Unmarshal(body, &data); err != nil {
				return nil, fmt.Errorf("%w: invalid JSON (%s)", ErrSteamAPI, safeURL)
			}
			if data == nil {
				return nil, fmt.Errorf("%w: non-object JSON (%s)", ErrSteamAPI, safeURL)
			}
			return data, nil
		}

		// Drain bounded non-200 bodies so keep-alive connections can be reused without unbounded reads.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxSteamErrorBodyBytes))
		resp.Body.Close()

		if status == http.StatusTooManyRequests {
			delay, occurredAt := backoff.Record429(retryAfter)
			limiter.PushCooldown(delay)
			if c.on429 != nil {
				if cbErr := c.on429(ctx, occurredAt); cbErr != nil {
					slog.Warn("failed to persist 429 telemetry", "err", c.safeText(cbErr.Error()))
				}
			}
			slog.Warn("steam HTTP 429", "url", safeURL, "attempt", attempt+1, "backoff_s", delay.Seconds())
			if attempt == c.maxRetries-1 {
				return nil, fmt.Errorf("%w: HTTP 429 on %s after %d attempts", ErrSteamRateLimit, safeURL, c.maxRetries)
			}
			// Limiter cooldown handles waiting on next Acquire without double sleeping.
			continue
		}

		if status >= 500 {
			delay := backoff.ComputeDelay(attempt, retryAfter)
			slog.Warn("steam HTTP 5xx", "status", status, "url", safeURL, "attempt", attempt+1, "backoff_s", delay.Seconds())
			if attempt == c.maxRetries-1 {
				return nil, fmt.Errorf("%w: %w: HTTP %d on %s", ErrSteamAPI, ErrSteamTransient, status, safeURL)
			}
			if err := c.sleepFn(ctx, delay); err != nil {
				return nil, err
			}
			continue
		}

		return nil, fmt.Errorf("%w: HTTP %d on %s", ErrSteamAPI, status, safeURL)
	}

	return nil, fmt.Errorf("%w: %w: exhausted retries on %s (%s)", ErrSteamAPI, ErrSteamTransient, safeURL, lastErr)
}

// 1. IStoreService/GetAppList/v1
func (c *SteamClient) GetAppList(ctx context.Context, ifModifiedSince *int64, lastAppID int64, maxResults int) ([]map[string]any, bool, int64, error) {
	key, err := c.requireAPIKey()
	if err != nil {
		return nil, false, 0, err
	}
	if maxResults <= 0 || maxResults > 50_000 {
		maxResults = 50_000
	}
	params := url.Values{
		"key":              {key},
		"include_games":    {"true"},
		"include_dlc":      {"false"},
		"include_software": {"false"},
		"include_videos":   {"false"},
		"include_hardware": {"false"},
		"max_results":      {strconv.Itoa(maxResults)},
	}
	if lastAppID > 0 {
		params.Set("last_appid", strconv.FormatInt(lastAppID, 10))
	}
	if ifModifiedSince != nil && *ifModifiedSince > 0 {
		params.Set("if_modified_since", strconv.FormatInt(*ifModifiedSince, 10))
	}

	payload, err := c.requestJSONWithLimit(ctx, c.apiBase+"/IStoreService/GetAppList/v1/", params, "api", appListMaxSteamResponseBytes)
	if err != nil {
		return nil, false, 0, err
	}
	body := asMap(payload["response"])
	rawApps := asSlice(body["apps"])
	apps := make([]map[string]any, 0, len(rawApps))
	for _, entry := range rawApps {
		if m, ok := entry.(map[string]any); ok {
			apps = append(apps, m)
		}
	}
	haveMore := toBool(body["have_more_results"])
	nextLast, _ := toInt64(body["last_appid"])
	return apps, haveMore, nextLast, nil
}

// 2. IStoreBrowseService/GetItems/v1
func (c *SteamClient) GetStoreBrowseItems(ctx context.Context, appids []int64, countryCode, language string) ([]map[string]any, error) {
	if len(appids) == 0 {
		return nil, nil
	}
	if countryCode == "" {
		countryCode = "US"
	}
	if language == "" {
		language = "english"
	}
	if len(appids) > 100 {
		appids = appids[:100]
	}
	ids := make([]map[string]int64, len(appids))
	for i, id := range appids {
		ids[i] = map[string]int64{"appid": id}
	}
	inputPayload := map[string]any{
		"ids": ids,
		"context": map[string]any{
			"language":     language,
			"country_code": countryCode,
			"steam_realm":  1,
		},
		"data_request": map[string]any{
			"include_assets":               true,
			"include_release":              true,
			"include_platforms":            true,
			"include_all_purchase_options": false,
			"include_screenshots":          true,
			"include_trailers":             true,
			"include_reviews":              true,
			"include_basic_info":           true,
			"include_tag_count":            20,
			"include_all_tags":             true,
		},
	}
	inputJSON, err := json.Marshal(inputPayload)
	if err != nil {
		return nil, err
	}
	params := url.Values{"input_json": {string(inputJSON)}}
	if c.apiKey != "" {
		params.Set("key", c.apiKey)
	}
	payload, err := c.requestJSON(ctx, c.apiBase+"/IStoreBrowseService/GetItems/v1/", params, "api")
	if err != nil {
		return nil, err
	}
	body := asMap(payload["response"])
	rawItems := asSlice(body["store_items"])
	out := make([]map[string]any, 0, len(rawItems))
	for _, entry := range rawItems {
		if m, ok := entry.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// 3. IStoreService/GetTagList/v1
func (c *SteamClient) GetTagList(ctx context.Context, language string) ([]map[string]any, error) {
	key, err := c.requireAPIKey()
	if err != nil {
		return nil, err
	}
	if language == "" {
		language = "english"
	}
	params := url.Values{"key": {key}, "language": {language}}
	payload, err := c.requestJSON(ctx, c.apiBase+"/IStoreService/GetTagList/v1/", params, "api")
	if err != nil {
		return nil, err
	}
	body := asMap(payload["response"])
	raw := asSlice(body["tags"])
	out := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		if m, ok := entry.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// 4. store.steampowered.com/api/appdetails
func (c *SteamClient) GetAppDetails(ctx context.Context, appid int64, language, cc string) (map[string]any, error) {
	if language == "" {
		language = "english"
	}
	if cc == "" {
		cc = "us"
	}
	params := url.Values{
		"appids": {strconv.FormatInt(appid, 10)},
		"l":      {language},
		"cc":     {cc},
	}
	payload, err := c.requestJSON(ctx, c.storeBase+"/api/appdetails", params, "storefront")
	if err != nil {
		return nil, err
	}
	entry := asMap(payload[strconv.FormatInt(appid, 10)])
	if !toBool(entry["success"]) {
		return nil, nil
	}
	data, ok := entry["data"].(map[string]any)
	if !ok {
		return nil, nil
	}
	return data, nil
}

// 5. store.steampowered.com/appreviews/{appid}?json=1
func (c *SteamClient) GetAppReviews(ctx context.Context, appid int64, language, reviewType string, numPerPage int) (map[string]any, []map[string]any, error) {
	key, err := c.requireAPIKey()
	if err != nil {
		return nil, nil, err
	}
	if language == "" {
		language = "english"
	}
	if reviewType == "" {
		reviewType = "all"
	}
	numPerPage = max(1, min(numPerPage, 100))
	params := url.Values{
		"key":           {key},
		"appid":         {strconv.FormatInt(appid, 10)},
		"filter":        {"all"},
		"language":      {language},
		"review_type":   {reviewType},
		"purchase_type": {"all"},
		"day_range":     {"365"},
		"num_per_page":  {strconv.Itoa(numPerPage)},
	}
	payload, err := c.requestJSON(ctx, fmt.Sprintf("%s/IUserReviewsService/GetAppReviews/v1/", c.apiBase), params, "api")
	if err != nil {
		return nil, nil, err
	}
	container := asMap(payload["response"])
	if len(container) == 0 {
		container = payload
	}
	summary := asMap(container["query_summary"])
	raw := asSlice(container["reviews"])
	reviews := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		if m, ok := entry.(map[string]any); ok {
			reviews = append(reviews, m)
		}
	}
	return summary, reviews, nil
}

// 6. IStoreQueryService/MoreLikeThis/v1
func (c *SteamClient) GetMoreLikeThis(ctx context.Context, appid int64, maxResults int) ([]int64, error) {
	maxResults = max(1, min(maxResults, 50))
	inputPayload := map[string]any{
		"item_id":      map[string]any{"appid": appid},
		"context":      map[string]any{"language": "english", "country_code": "US", "steam_realm": 1},
		"data_request": map[string]any{"include_basic_info": false},
		"options":      map[string]any{"count": maxResults},
	}
	inputJSON, err := json.Marshal(inputPayload)
	if err != nil {
		return nil, err
	}
	params := url.Values{"input_json": {string(inputJSON)}}
	if c.apiKey != "" {
		params.Set("key", c.apiKey)
	}
	payload, err := c.requestJSON(ctx, c.apiBase+"/IStoreQueryService/MoreLikeThis/v1/", params, "api")
	if err != nil {
		return nil, err
	}
	body := asMap(payload["response"])
	rawIDs := asSlice(body["ids"])
	if len(rawIDs) == 0 {
		rawIDs = asSlice(body["store_items"])
	}
	out := make([]int64, 0, maxResults)
	seen := make(map[int64]struct{}, maxResults)
	for _, entry := range rawIDs {
		var raw any = entry
		if m, ok := entry.(map[string]any); ok {
			if v, exists := m["appid"]; exists {
				raw = v
			} else {
				raw = m["id"]
			}
		}
		id, ok := toInt64(raw)
		if !ok || id <= 0 || id == appid {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
		if len(out) >= maxResults {
			break
		}
	}
	return out, nil
}

// 7a. ISteamUserStats/GetSchemaForGame/v2
func (c *SteamClient) GetAchievementsSchema(ctx context.Context, appid int64) ([]map[string]any, error) {
	key, err := c.requireAPIKey()
	if err != nil {
		return nil, err
	}
	params := url.Values{
		"key":   {key},
		"appid": {strconv.FormatInt(appid, 10)},
		"l":     {"english"},
	}
	payload, err := c.requestJSON(ctx, c.apiBase+"/ISteamUserStats/GetSchemaForGame/v2/", params, "api")
	if err != nil {
		return nil, err
	}
	game := asMap(payload["game"])
	stats := asMap(game["availableGameStats"])
	raw := asSlice(stats["achievements"])
	out := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		if m, ok := entry.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// 7b. ISteamUserStats/GetGlobalAchievementPercentagesForApp/v2
func (c *SteamClient) GetGlobalAchievementPercentages(ctx context.Context, appid int64) (map[string]float64, error) {
	params := url.Values{"gameid": {strconv.FormatInt(appid, 10)}}
	payload, err := c.requestJSON(ctx, c.apiBase+"/ISteamUserStats/GetGlobalAchievementPercentagesForApp/v2/", params, "api")
	if err != nil {
		return nil, err
	}
	root := asMap(payload["achievementpercentages"])
	raw := asSlice(root["achievements"])
	out := make(map[string]float64, len(raw))
	for _, entry := range raw {
		m := asMap(entry)
		name := strings.TrimSpace(toString(m["name"]))
		if name == "" {
			continue
		}
		if pct, ok := toFloat64(m["percent"]); ok {
			out[name] = pct
		}
	}
	return out, nil
}

// 8. ISteamNews/GetNewsForApp/v2
func (c *SteamClient) GetPatchNotes(ctx context.Context, appid int64, count int) ([]map[string]any, error) {
	count = max(1, min(count, 50))
	params := url.Values{
		"appid":     {strconv.FormatInt(appid, 10)},
		"count":     {strconv.Itoa(count)},
		"maxlength": {"800"},
		"feeds":     {"steam_community_announcements"},
	}
	payload, err := c.requestJSON(ctx, c.apiBase+"/ISteamNews/GetNewsForApp/v2/", params, "api")
	if err != nil {
		return nil, err
	}
	appnews := asMap(payload["appnews"])
	raw := asSlice(appnews["newsitems"])
	out := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		if m, ok := entry.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// 9. saleaction/ajaxgetdeckappcompatibilityreport
func (c *SteamClient) GetDeckCompatibility(ctx context.Context, appid int64) (map[string]any, error) {
	params := url.Values{"nAppID": {strconv.FormatInt(appid, 10)}}
	return c.requestJSON(ctx, c.storeBase+"/saleaction/ajaxgetdeckappcompatibilityreport", params, "storefront")
}
