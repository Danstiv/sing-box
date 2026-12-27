package ccm

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"time"

	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/service/filemanager"
)

const (
	oauth2ClientID          = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	oauth2TokenURL          = "https://console.anthropic.com/v1/oauth/token"
	claudeAPIBaseURL        = "https://api.anthropic.com"
	tokenRefreshBufferMs    = 60000
	anthropicBetaOAuthValue = "oauth-2025-04-20"
)

func getRealUser() (*user.User, error) {
	if sudoUser := os.Getenv("SUDO_USER"); sudoUser != "" {
		sudoUserInfo, err := user.Lookup(sudoUser)
		if err == nil {
			return sudoUserInfo, nil
		}
	}
	return user.Current()
}

func getDefaultCredentialsPath() (string, error) {
	if configDir := os.Getenv("CLAUDE_CONFIG_DIR"); configDir != "" {
		return filepath.Join(configDir, ".credentials.json"), nil
	}
	userInfo, err := getRealUser()
	if err != nil {
		return "", err
	}
	return filepath.Join(userInfo.HomeDir, ".claude", ".credentials.json"), nil
}

func readCredentialsFromFile(ctx context.Context, path string) (*oauthCredentials, error) {
	data, err := filemanager.ReadFile(ctx, path)
	if err != nil {
		return nil, err
	}
	var credentialsContainer struct {
		ClaudeAIAuth *oauthCredentials `json:"claudeAiOauth,omitempty"`
	}
	err = json.Unmarshal(data, &credentialsContainer)
	if err != nil {
		return nil, err
	}
	if credentialsContainer.ClaudeAIAuth == nil {
		return nil, E.New("claudeAiOauth field not found in credentials")
	}
	return credentialsContainer.ClaudeAIAuth, nil
}

func writeCredentialsToFile(ctx context.Context, oauthCredentials *oauthCredentials, path string) error {
	existingData, err := filemanager.ReadFile(ctx, path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	data, err := mergeCredentialsJSON(existingData, oauthCredentials)
	if err != nil {
		return err
	}
	return filemanager.WriteFile(ctx, path, data, 0o600)
}

// mergeCredentialsJSON overlays known fields onto the existing credentials document,
// so fields written by Claude Code that ccm does not model survive a token refresh.
func mergeCredentialsJSON(existingData []byte, oauthCredentials *oauthCredentials) ([]byte, error) {
	document := make(map[string]json.RawMessage)
	claudeAIAuth := make(map[string]json.RawMessage)
	if len(existingData) > 0 {
		err := json.Unmarshal(existingData, &document)
		if err != nil {
			return nil, E.Cause(err, "parse existing credentials")
		}
		if document == nil {
			document = make(map[string]json.RawMessage)
		}
		if rawClaudeAIAuth, exists := document["claudeAiOauth"]; exists {
			err = json.Unmarshal(rawClaudeAIAuth, &claudeAIAuth)
			if err != nil {
				return nil, E.Cause(err, "parse existing claudeAiOauth")
			}
			if claudeAIAuth == nil {
				claudeAIAuth = make(map[string]json.RawMessage)
			}
		}
	}

	knownData, err := json.Marshal(oauthCredentials)
	if err != nil {
		return nil, err
	}
	var knownFields map[string]json.RawMessage
	err = json.Unmarshal(knownData, &knownFields)
	if err != nil {
		return nil, err
	}
	maps.Copy(claudeAIAuth, knownFields)

	document["claudeAiOauth"], err = json.Marshal(claudeAIAuth)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(document, "", "  ")
}

type oauthCredentials struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresAt    int64  `json:"expiresAt"`
	// RefreshTokenExpiresAt is the login expiry shown by `claude auth status`, in unix milliseconds.
	RefreshTokenExpiresAt int64    `json:"refreshTokenExpiresAt,omitempty"`
	Scopes                []string `json:"scopes,omitempty"`
	SubscriptionType      string   `json:"subscriptionType,omitempty"`
	IsMax                 bool     `json:"isMax,omitempty"`
}

func (c *oauthCredentials) needsRefresh() bool {
	if c.ExpiresAt == 0 {
		return false
	}
	return time.Now().UnixMilli() >= c.ExpiresAt-tokenRefreshBufferMs
}

func refreshToken(httpClient *http.Client, credentials *oauthCredentials) (*oauthCredentials, error) {
	if credentials.RefreshToken == "" {
		return nil, E.New("refresh token is empty")
	}

	requestBody, err := json.Marshal(map[string]string{
		"grant_type":    "refresh_token",
		"refresh_token": credentials.RefreshToken,
		"client_id":     oauth2ClientID,
	})
	if err != nil {
		return nil, E.Cause(err, "marshal request")
	}

	request, err := http.NewRequest("POST", oauth2TokenURL, bytes.NewReader(requestBody))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")

	response, err := httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		return nil, E.New("refresh failed: ", response.Status, " ", string(body))
	}

	var tokenResponse struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		// Optional: when absent, the previously known login expiry is kept.
		RefreshTokenExpiresIn int64 `json:"refresh_token_expires_in"`
	}
	err = json.NewDecoder(response.Body).Decode(&tokenResponse)
	if err != nil {
		return nil, E.Cause(err, "decode response")
	}

	newCredentials := *credentials
	newCredentials.AccessToken = tokenResponse.AccessToken
	if tokenResponse.RefreshToken != "" {
		newCredentials.RefreshToken = tokenResponse.RefreshToken
	}
	now := time.Now()
	newCredentials.ExpiresAt = now.UnixMilli() + int64(tokenResponse.ExpiresIn)*1000
	if tokenResponse.RefreshTokenExpiresIn > 0 {
		newCredentials.RefreshTokenExpiresAt = now.UnixMilli() + tokenResponse.RefreshTokenExpiresIn*1000
	}

	return &newCredentials, nil
}
