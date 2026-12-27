package ccm

import (
	"encoding/json"
	"net/http"
	"time"
)

const authStatusPath = "/ccm/auth"

// authStatusResponse describes the upstream Claude login; tokens themselves are never exposed.
type authStatusResponse struct {
	SubscriptionType     string     `json:"subscription_type,omitempty"`
	Scopes               []string   `json:"scopes,omitempty"`
	LoginExpiresAt       *time.Time `json:"login_expires_at"`
	AccessTokenExpiresAt *time.Time `json:"access_token_expires_at"`
}

func convertUnixMilliToTime(unixMilli int64) *time.Time {
	if unixMilli <= 0 {
		return nil
	}
	timestamp := time.UnixMilli(unixMilli).UTC()
	return &timestamp
}

func (s *Service) serveAuthStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, r, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s.buildAuthStatusResponse())
}

func (s *Service) buildAuthStatusResponse() authStatusResponse {
	s.accessMutex.RLock()
	defer s.accessMutex.RUnlock()
	return authStatusResponse{
		SubscriptionType:     s.credentials.SubscriptionType,
		Scopes:               s.credentials.Scopes,
		LoginExpiresAt:       convertUnixMilliToTime(s.credentials.RefreshTokenExpiresAt),
		AccessTokenExpiresAt: convertUnixMilliToTime(s.credentials.ExpiresAt),
	}
}

const statusPath = "/ccm/status"

// statusResponse combines /ccm/auth and /ccm/rate-limits; RateLimits is null until headers are observed.
type statusResponse struct {
	Auth       authStatusResponse  `json:"auth"`
	RateLimits *rateLimitsResponse `json:"rate_limits"`
}

func (s *Service) serveStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, r, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(statusResponse{
		Auth:       s.buildAuthStatusResponse(),
		RateLimits: s.buildRateLimitsResponse(),
	})
}
