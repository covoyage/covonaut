package browser_providers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/covoyage/covonaut/pkg/util"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type FirecrawlProvider struct {
	apiKey     string
	apiURL     string
	ttl        int
	httpClient *http.Client
}

func NewFirecrawlProvider() *FirecrawlProvider {
	ttl := 300
	if envTTL := os.Getenv("FIRECRAWL_BROWSER_TTL"); envTTL != "" {
		if t, err := strconv.Atoi(envTTL); err == nil && t > 0 {
			ttl = t
		}
	}

	apiURL := "https://api.firecrawl.dev"
	if envURL := os.Getenv("FIRECRAWL_API_URL"); envURL != "" {
		apiURL = strings.TrimRight(envURL, "/")
	}

	return &FirecrawlProvider{
		apiKey: os.Getenv("FIRECRAWL_API_KEY"),
		apiURL: apiURL,
		ttl:    ttl,
		httpClient: &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: util.StripAuthOnCrossHostRedirect,
		},
	}
}

func (p *FirecrawlProvider) ProviderName() string {
	return "firecrawl"
}

func (p *FirecrawlProvider) IsConfigured() bool {
	return p.apiKey != ""
}

func (p *FirecrawlProvider) CreateSession(taskID string) (map[string]string, error) {
	reqBody := map[string]any{
		"ttl": p.ttl,
	}

	data, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal request body: %w", err)
	}

	req, err := http.NewRequest("POST", p.apiURL+"/v2/browser", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.apiKey)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxProviderErrorBytes))
		return nil, fmt.Errorf("firecrawl API error %d: %s", resp.StatusCode, string(body))
	}

	var result map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxProviderResponseBytes)).Decode(&result); err != nil {
		return nil, err
	}

	sessionID, _ := result["id"].(string)
	cdpURL, _ := result["cdpUrl"].(string)

	return map[string]string{
		"session_id": sessionID,
		"cdp_url":    cdpURL,
	}, nil
}

func (p *FirecrawlProvider) CloseSession(sessionID string) error {
	req, err := http.NewRequest("DELETE", fmt.Sprintf("%s/v2/browser/%s", strings.TrimRight(p.apiURL, "/"), url.PathEscape(sessionID)), nil)
	if err != nil {
		return err
	}

	req.Header.Set("Authorization", "Bearer "+p.apiKey)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxProviderErrorBytes))
		return fmt.Errorf("firecrawl close error %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

func (p *FirecrawlProvider) EmergencyCleanup(sessionID string) {
	_ = p.CloseSession(sessionID)
}
