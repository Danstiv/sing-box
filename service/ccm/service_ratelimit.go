package ccm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	oauthUsagePath = "/api/oauth/usage"
	rateLimitsPath = "/ccm/rate-limits"

	rateLimitHeaderPrefix = "anthropic-ratelimit-unified-"

	oauthUsageCacheTTL     = 60 * time.Second
	oauthUsageFetchTimeout = 30 * time.Second
)

// rateLimitSnapshot keeps the unified rate limit headers from the latest upstream response.
// Header values that are valid JSON (numbers, usage-scopes object) are kept as JSON, the rest as strings.
type rateLimitSnapshot struct {
	access    sync.RWMutex
	headers   map[string]json.RawMessage
	updatedAt time.Time
}

func (s *rateLimitSnapshot) update(headers http.Header) {
	values := make(map[string]json.RawMessage)
	for key, headerValues := range headers {
		name, found := strings.CutPrefix(strings.ToLower(key), rateLimitHeaderPrefix)
		if !found || name == "" || len(headerValues) == 0 {
			continue
		}
		value := strings.TrimSpace(headerValues[0])
		if json.Valid([]byte(value)) {
			values[name] = json.RawMessage(value)
		} else {
			values[name], _ = json.Marshal(value)
		}
	}
	if len(values) == 0 {
		return
	}
	s.access.Lock()
	s.headers = values
	s.updatedAt = time.Now()
	s.access.Unlock()
}

type rateLimitsResponse struct {
	UpdatedAt  time.Time                  `json:"updated_at"`
	AgeSeconds int64                      `json:"age_seconds"`
	Headers    map[string]json.RawMessage `json:"headers"`
}

// buildRateLimitsResponse returns nil until the first upstream response with rate limit headers.
func (s *Service) buildRateLimitsResponse() *rateLimitsResponse {
	s.rateLimits.access.RLock()
	headers := s.rateLimits.headers
	updatedAt := s.rateLimits.updatedAt
	s.rateLimits.access.RUnlock()

	if headers == nil {
		return nil
	}
	return &rateLimitsResponse{
		UpdatedAt:  updatedAt.UTC(),
		AgeSeconds: int64(time.Since(updatedAt).Seconds()),
		Headers:    headers,
	}
}

func (s *Service) serveRateLimits(w http.ResponseWriter, r *http.Request) {
	response := s.buildRateLimitsResponse()
	if response == nil {
		writeJSONError(w, r, http.StatusNotFound, "not_found_error", "no rate limit headers observed yet")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// oauthUsageCache shields the heavily rate limited upstream usage endpoint.
// The mutex is held during the upstream fetch so concurrent clients share one request.
type oauthUsageCache struct {
	access     sync.Mutex
	response   *upstreamResponse
	fetchedAt  time.Time
	resetsAt   time.Time
	retryAfter time.Time
}

type upstreamResponse struct {
	statusCode      int
	contentType     string
	contentEncoding string
	retryAfter      string
	body            []byte
}

func (s *Service) serveOAuthUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, r, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}

	response, fetchedAt, cacheState, ok := s.loadOAuthUsage(w, r)
	if !ok {
		return
	}

	if response.contentType != "" {
		w.Header().Set("Content-Type", response.contentType)
	}
	if response.contentEncoding != "" {
		w.Header().Set("Content-Encoding", response.contentEncoding)
	}
	if response.retryAfter != "" {
		w.Header().Set("Retry-After", response.retryAfter)
	}
	if !fetchedAt.IsZero() {
		w.Header().Set("Age", strconv.FormatInt(int64(time.Since(fetchedAt).Seconds()), 10))
	}
	w.Header().Set("X-CCM-Cache", cacheState)
	w.WriteHeader(response.statusCode)
	_, _ = w.Write(response.body)
}

// loadOAuthUsage returns the response to send, its fetch time (zero for uncached responses)
// and cache state: hit, miss, stale or bypass. On false an error is already written.
func (s *Service) loadOAuthUsage(w http.ResponseWriter, r *http.Request) (*upstreamResponse, time.Time, string, bool) {
	cache := &s.oauthUsage
	cache.access.Lock()
	defer cache.access.Unlock()

	now := time.Now()
	if cache.response != nil && now.Sub(cache.fetchedAt) < oauthUsageCacheTTL &&
		(cache.resetsAt.IsZero() || now.Before(cache.resetsAt)) {
		return cache.response, cache.fetchedAt, "hit", true
	}
	if now.Before(cache.retryAfter) {
		if cache.response != nil {
			return cache.response, cache.fetchedAt, "stale", true
		}
		return &upstreamResponse{
			statusCode:  http.StatusTooManyRequests,
			contentType: "application/json",
			retryAfter:  strconv.FormatInt(int64(cache.retryAfter.Sub(now).Seconds())+1, 10),
			body:        []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"upstream usage endpoint is rate limited"}}`),
		}, time.Time{}, "bypass", true
	}

	// Detached from the client so a disconnecting client does not abort the shared fetch.
	ctx, cancel := context.WithTimeout(s.ctx, oauthUsageFetchTimeout)
	defer cancel()
	request, ok := s.newUpstreamRequest(w, r, ctx, nil, true)
	if !ok {
		return nil, time.Time{}, "", false
	}

	response, err := s.fetchUpstream(request)
	if err != nil {
		s.logger.Warn("fetch oauth usage: ", err)
		if cache.response != nil {
			return cache.response, cache.fetchedAt, "stale", true
		}
		writeJSONError(w, r, http.StatusBadGateway, "api_error", err.Error())
		return nil, time.Time{}, "", false
	}

	switch response.statusCode {
	case http.StatusOK:
		cache.response = response
		cache.fetchedAt = now
		cache.resetsAt = parseEarliestResetsAt(response.body)
		return response, now, "miss", true
	case http.StatusTooManyRequests:
		cache.retryAfter = now.Add(parseRetryAfter(response.retryAfter, now, oauthUsageCacheTTL))
		s.logger.Warn("oauth usage rate limited upstream, retry after ", cache.retryAfter.Sub(now).Round(time.Second))
	default:
		s.logger.Warn("oauth usage upstream status ", response.statusCode)
	}
	if cache.response != nil {
		return cache.response, cache.fetchedAt, "stale", true
	}
	return response, time.Time{}, "bypass", true
}

// parseEarliestResetsAt returns the earliest limits[].resets_at of a usage response,
// or zero if the body has no parsable reset times.
func parseEarliestResetsAt(body []byte) time.Time {
	var usage struct {
		Limits []struct {
			ResetsAt string `json:"resets_at"`
		} `json:"limits"`
	}
	if json.Unmarshal(body, &usage) != nil {
		return time.Time{}
	}
	var earliest time.Time
	for _, limit := range usage.Limits {
		resetsAt, err := time.Parse(time.RFC3339, limit.ResetsAt)
		if err != nil {
			continue
		}
		if earliest.IsZero() || resetsAt.Before(earliest) {
			earliest = resetsAt
		}
	}
	return earliest
}

func (s *Service) fetchUpstream(request *http.Request) (*upstreamResponse, error) {
	response, err := s.httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	return &upstreamResponse{
		statusCode:      response.StatusCode,
		contentType:     response.Header.Get("Content-Type"),
		contentEncoding: response.Header.Get("Content-Encoding"),
		retryAfter:      response.Header.Get("Retry-After"),
		body:            body,
	}, nil
}

func parseRetryAfter(value string, now time.Time, fallback time.Duration) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if retryAt, err := http.ParseTime(value); err == nil && retryAt.After(now) {
		return retryAt.Sub(now)
	}
	return fallback
}
