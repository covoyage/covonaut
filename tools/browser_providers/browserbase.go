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

const (
	maxProviderResponseBytes = 1 * 1024 * 1024
	maxProviderErrorBytes    = 64 * 1024
)

type BrowserbaseProvider struct {
	apiKey     string
	projectID  string
	baseURL    string
	proxies    bool
	stealth    bool
	keepAlive  bool
	timeout    int // session timeout in seconds
	httpClient *http.Client
}

func NewBrowserbaseProvider() *BrowserbaseProvider {
	return &BrowserbaseProvider{
		apiKey:    os.Getenv("BROWSERBASE_API_KEY"),
		projectID: os.Getenv("BROWSERBASE_PROJECT_ID"),
		baseURL:   "https://api.browserbase.com",
		proxies:   GetEnvBool("BROWSERBASE_PROXIES", true),
		stealth:   GetEnvBool("BROWSERBASE_ADVANCED_STEALTH", false),
		keepAlive: GetEnvBool("BROWSERBASE_KEEP_ALIVE", true),
		timeout:   300, // 300 seconds (5 minutes)
		httpClient: &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: util.StripAuthOnCrossHostRedirect,
		},
	}
}

func (p *BrowserbaseProvider) apiBaseURL() string {
	if p.baseURL != "" {
		return strings.TrimRight(p.baseURL, "/")
	}
	return "https://api.browserbase.com"
}

func (p *BrowserbaseProvider) ProviderName() string {
	return "browserbase"
}

func (p *BrowserbaseProvider) IsConfigured() bool {
	return p.apiKey != "" && p.projectID != ""
}

func (p *BrowserbaseProvider) CreateSession(taskID string) (map[string]string, error) {
	timeout := p.timeout
	if customTimeout := os.Getenv("BROWSERBASE_SESSION_TIMEOUT"); customTimeout != "" {
		if t, err := strconv.Atoi(customTimeout); err == nil && t > 0 {
			timeout = t
		}
	}

	reqBody := map[string]any{
		"projectId": p.projectID,
		"keepAlive": p.keepAlive,
		"timeout":   timeout,
	}

	if p.proxies {
		reqBody["proxies"] = true
	}
	if p.stealth {
		reqBody["advancedStealth"] = true
	}

	return p.createSessionWithBody(reqBody, !p.proxies, !p.keepAlive)
}

func (p *BrowserbaseProvider) createSessionWithBody(reqBody map[string]any, triedNoProxies, triedNoKeepAlive bool) (map[string]string, error) {
	data, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal request body: %w", err)
	}

	req, err := http.NewRequest("POST", p.apiBaseURL()+"/v1/sessions", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-bb-api-key", p.apiKey)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode == http.StatusPaymentRequired {
		if !triedNoProxies {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxProviderErrorBytes))
			resp.Body.Close()
			reqBody["proxies"] = false
			return p.createSessionWithBody(reqBody, true, triedNoKeepAlive)
		}
		if !triedNoKeepAlive {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxProviderErrorBytes))
			resp.Body.Close()
			reqBody["keepAlive"] = false
			return p.createSessionWithBody(reqBody, triedNoProxies, true)
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxProviderErrorBytes))
		return nil, fmt.Errorf("browserbase API error %d: %s", resp.StatusCode, string(body))
	}

	var result map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxProviderResponseBytes)).Decode(&result); err != nil {
		return nil, err
	}

	sessionID, _ := result["id"].(string)
	connectURL, _ := result["connectUrl"].(string)
	debugURL, _ := result["debuggerFullscreenUrl"].(string)

	cdpURL := connectURL
	if cdpURL == "" {
		cdpURL = debugURL
	}

	return map[string]string{
		"session_id": sessionID,
		"cdp_url":    cdpURL,
	}, nil
}

func (p *BrowserbaseProvider) CloseSession(sessionID string) error {
	reqBody := map[string]any{
		"status": "REQUEST_RELEASE",
	}

	data, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("marshal request body: %w", err)
	}

	endpoint := fmt.Sprintf("%s/v1/sessions/%s", p.apiBaseURL(), url.PathEscape(sessionID))
	req, err := http.NewRequest("POST", endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-bb-api-key", p.apiKey)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxProviderErrorBytes))
		return fmt.Errorf("browserbase close error %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

func (p *BrowserbaseProvider) EmergencyCleanup(sessionID string) {
	_ = p.CloseSession(sessionID)
}
