package a2a

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/covoyage/covonaut/pkg/util"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// Client calls remote A2A agents.
// ---------------------------------------------------------------------------

// Client is an A2A client for interacting with remote agents.
type Client struct {
	baseURL      string
	httpClient   *http.Client
	apiKey       string
	bearerToken  string
	v1Extensions []string
	rest         bool

	mu           sync.RWMutex
	idCounter    int64
	maxRetries   int
	retryBackoff time.Duration
}

// V1Client exposes the A2A 1.0 JSON-RPC API while Client retains legacy APIs.
type V1Client struct{ client *Client }

type V1TaskStream struct {
	body   io.ReadCloser
	reader *util.Reader
	closed bool
	mu     sync.Mutex
	rest   bool
}

// V1 returns an A2A 1.0 client facade sharing this client's transport and auth.
func (c *Client) V1() *V1Client { return &V1Client{client: c} }

// ClientOption configures a Client.
type ClientOption func(*Client)

// WithHTTPClient sets a custom HTTP client.
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *Client) {
		c.httpClient = hc
	}
}

// WithAPIKey sets an API key for authentication (sent as X-API-Key header).
func WithAPIKey(key string) ClientOption {
	return func(c *Client) {
		c.apiKey = key
	}
}

// WithBearerToken sets a Bearer token for authentication (sent as Authorization header).
func WithBearerToken(token string) ClientOption {
	return func(c *Client) {
		c.bearerToken = token
	}
}

// WithRetry sets retry policy for the client.
func WithRetry(maxRetries int, backoff time.Duration) ClientOption {
	return func(c *Client) {
		c.maxRetries = maxRetries
		c.retryBackoff = backoff
	}
}

// WithRequestedA2AExtensions declares extension URIs on all A2A 1.0 requests.
func WithRequestedA2AExtensions(extensions ...string) ClientOption {
	return func(c *Client) {
		c.v1Extensions = append([]string(nil), extensions...)
	}
}

// NewClient creates an A2A client targeting the given agent URL.
func NewClient(baseURL string, opts ...ClientOption) *Client {
	c := &Client{
		baseURL: strings.TrimSuffix(baseURL, "/"),
		httpClient: &http.Client{
			Timeout: 0,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 100,
				IdleConnTimeout:     90 * time.Second,
				DialContext: (&net.Dialer{
					Timeout:   30 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 30 * time.Second,
			},
			CheckRedirect: util.StripAuthOnCrossHostRedirect,
		},
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// setAuthHeaders applies authentication headers to the request.
func (c *Client) setAuthHeaders(req *http.Request) {
	if c.apiKey != "" {
		req.Header.Set("X-API-Key", c.apiKey)
	}
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
}

// ---------------------------------------------------------------------------
// Discovery
// ---------------------------------------------------------------------------

// GetAgentCard fetches the standard Agent Card, falling back to the legacy path.
func (c *Client) GetAgentCard(ctx context.Context) (*AgentCard, error) {
	card, status, err := c.getAgentCardAt(ctx, "/.well-known/agent-card.json")
	if err == nil {
		return card, nil
	}
	if status != http.StatusNotFound {
		return nil, err
	}
	card, _, err = c.getAgentCardAt(ctx, "/.well-known/agent.json")
	return card, err
}

func (c *Client) getAgentCardAt(ctx context.Context, path string) (*AgentCard, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, 0, err
	}
	c.setAuthHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, resp.StatusCode, fmt.Errorf("agent card: %d %s", resp.StatusCode, string(body))
	}

	if path == "/.well-known/agent-card.json" {
		var card V1AgentCard
		if err := json.NewDecoder(resp.Body).Decode(&card); err != nil {
			return nil, resp.StatusCode, fmt.Errorf("decode A2A v1 Agent Card: %w", err)
		}
		legacy := agentCardV1ToLegacy(card)
		return &legacy, resp.StatusCode, nil
	}
	var legacy AgentCard
	if err := json.NewDecoder(resp.Body).Decode(&legacy); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("decode legacy Agent Card: %w", err)
	}
	return &legacy, resp.StatusCode, nil
}

func agentCardV1ToLegacy(card V1AgentCard) AgentCard {
	legacy := AgentCard{
		Name:               card.Name,
		Description:        card.Description,
		Version:            card.Version,
		DocumentationURL:   card.DocumentationURL,
		Capabilities:       AgentCapabilities{Streaming: card.Capabilities.Streaming, PushNotifications: card.Capabilities.PushNotifications, ExtendedAgentCard: card.Capabilities.ExtendedAgentCard},
		DefaultInputModes:  append([]string(nil), card.DefaultInputModes...),
		DefaultOutputModes: append([]string(nil), card.DefaultOutputModes...),
	}
	if len(card.SupportedInterfaces) > 0 {
		legacy.URL = card.SupportedInterfaces[0].URL
	}
	if card.Provider != nil {
		legacy.Provider = &AgentProvider{Organization: card.Provider.Organization, URL: card.Provider.URL}
	}
	legacy.Skills = make([]AgentSkill, 0, len(card.Skills))
	for _, skill := range card.Skills {
		legacy.Skills = append(legacy.Skills, AgentSkill{
			ID: skill.ID, Name: skill.Name, Description: skill.Description,
			Tags: append([]string(nil), skill.Tags...), Examples: append([]string(nil), skill.Examples...),
			InputModes: append([]string(nil), skill.InputModes...), OutputModes: append([]string(nil), skill.OutputModes...),
		})
	}
	for _, scheme := range card.SecuritySchemes {
		switch {
		case scheme.HTTPAuth != nil:
			legacy.Authentication = &AgentAuthentication{Schemes: appendScheme(legacy.Authentication, scheme.HTTPAuth.Scheme)}
		case scheme.APIKey != nil:
			legacy.Authentication = &AgentAuthentication{Schemes: appendScheme(legacy.Authentication, "apiKey")}
		}
	}
	return legacy
}

func appendScheme(authentication *AgentAuthentication, scheme string) []string {
	if authentication == nil {
		return []string{scheme}
	}
	return append(authentication.Schemes, scheme)
}

// ---------------------------------------------------------------------------
// Task operations
// ---------------------------------------------------------------------------

func (c *V1Client) SendMessage(ctx context.Context, req V1SendMessageRequest) (*V1SendMessageResponse, error) {
	if c.client.rest {
		return c.restSendMessage(ctx, req)
	}
	var result V1SendMessageResponse
	if err := c.call(ctx, "SendMessage", req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *V1Client) GetAgentCard(ctx context.Context) (*V1AgentCard, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.client.baseURL+"/.well-known/agent-card.json", nil)
	if err != nil {
		return nil, err
	}
	c.client.setAuthHeaders(request)
	response, err := c.client.httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		return nil, fmt.Errorf("A2A v1 Agent Card HTTP %d: %s", response.StatusCode, body)
	}
	var card V1AgentCard
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&card); err != nil {
		return nil, fmt.Errorf("decode A2A v1 Agent Card: %w", err)
	}
	return &card, nil
}

func (c *V1Client) GetTask(ctx context.Context, req V1GetTaskRequest) (*V1Task, error) {
	if c.client.rest {
		return c.restGetTask(ctx, req)
	}
	var result V1Task
	if err := c.call(ctx, "GetTask", req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *V1Client) ListTasks(ctx context.Context, req V1ListTasksRequest) (*V1ListTasksResponse, error) {
	if c.client.rest {
		return c.restListTasks(ctx, req)
	}
	var result V1ListTasksResponse
	if err := c.call(ctx, "ListTasks", req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *V1Client) CancelTask(ctx context.Context, id string) (*V1Task, error) {
	if c.client.rest {
		return c.restCancelTask(ctx, id)
	}
	var result V1Task
	if err := c.call(ctx, "CancelTask", map[string]string{"id": id}, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *V1Client) SendStreamingMessage(ctx context.Context, req V1SendMessageRequest) (*V1TaskStream, error) {
	if c.client.rest {
		return c.restSendStreamingMessage(ctx, req)
	}
	return c.openStream(ctx, "SendStreamingMessage", req)
}

func (c *V1Client) SubscribeToTask(ctx context.Context, id string) (*V1TaskStream, error) {
	if c.client.rest {
		return c.restSubscribeToTask(ctx, id)
	}
	return c.openStream(ctx, "SubscribeToTask", map[string]string{"id": id})
}

func (c *V1Client) CreateTaskPushNotificationConfig(ctx context.Context, config V1TaskPushNotificationConfig) (*V1TaskPushNotificationConfig, error) {
	if c.client.rest {
		return c.restCreatePushConfig(ctx, config)
	}
	var result V1TaskPushNotificationConfig
	if err := c.call(ctx, "CreateTaskPushNotificationConfig", config, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *V1Client) GetTaskPushNotificationConfig(ctx context.Context, ref V1PushConfigRef) (*V1TaskPushNotificationConfig, error) {
	if c.client.rest {
		return c.restGetPushConfig(ctx, ref)
	}
	var result V1TaskPushNotificationConfig
	if err := c.call(ctx, "GetTaskPushNotificationConfig", ref, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *V1Client) ListTaskPushNotificationConfigs(ctx context.Context, req V1ListPushConfigsRequest) (*V1ListPushConfigsResponse, error) {
	if c.client.rest {
		return c.restListPushConfigs(ctx, req)
	}
	var result V1ListPushConfigsResponse
	if err := c.call(ctx, "ListTaskPushNotificationConfigs", req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *V1Client) DeleteTaskPushNotificationConfig(ctx context.Context, ref V1PushConfigRef) error {
	if c.client.rest {
		return c.restDeletePushConfig(ctx, ref)
	}
	var result map[string]any
	return c.call(ctx, "DeleteTaskPushNotificationConfig", ref, &result)
}

func (c *V1Client) GetExtendedAgentCard(ctx context.Context) (*V1AgentCard, error) {
	if c.client.rest {
		return c.restGetExtendedAgentCard(ctx)
	}
	var result V1AgentCard
	if err := c.call(ctx, "GetExtendedAgentCard", map[string]any{}, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *V1Client) openStream(ctx context.Context, method string, params any) (*V1TaskStream, error) {
	rpcRequest := JSONRPCRequest{JSONRPC: "2.0", ID: c.client.nextID(), Method: method}
	data, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	rpcRequest.Params = data
	body, err := json.Marshal(rpcRequest)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.client.baseURL+"/", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("A2A-Version", a2aProtocolVersion)
	c.client.setV1ExtensionHeader(request)
	c.client.setAuthHeaders(request)
	response, err := c.client.httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		responseBody, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		response.Body.Close()
		return nil, fmt.Errorf("A2A v1 stream HTTP %d: %s", response.StatusCode, responseBody)
	}
	if !strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream") {
		response.Body.Close()
		return nil, fmt.Errorf("A2A v1 stream expected text/event-stream, got %q", response.Header.Get("Content-Type"))
	}
	return &V1TaskStream{body: response.Body, reader: util.NewReader(response.Body, 0, 0)}, nil
}

func (s *V1TaskStream) Recv() (*V1StreamResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, io.EOF
	}
	for {
		ev, err := s.reader.Next()
		if err != nil {
			if err == io.EOF {
				s.closed = true
			}
			return nil, err
		}
		payload := bytes.TrimSpace([]byte(ev.Data))
		if len(payload) == 0 {
			continue
		}
		if s.rest {
			// REST transport: SSE data is a direct V1StreamResponse JSON.
			var result V1StreamResponse
			if err := json.Unmarshal(payload, &result); err != nil {
				return nil, fmt.Errorf("decode REST stream event: %w", err)
			}
			return &result, nil
		}
		// JSON-RPC transport: SSE data is wrapped in a JSON-RPC result envelope.
		var envelope struct {
			Result json.RawMessage `json:"result"`
			Error  *JSONRPCError   `json:"error,omitempty"`
		}
		if err := json.Unmarshal(payload, &envelope); err != nil {
			return nil, fmt.Errorf("decode A2A v1 stream envelope: %w", err)
		}
		if envelope.Error != nil {
			return nil, envelope.Error
		}
		var result V1StreamResponse
		if err := json.Unmarshal(envelope.Result, &result); err != nil {
			return nil, fmt.Errorf("decode A2A v1 stream result: %w", err)
		}
		return &result, nil
	}
}

func (s *V1TaskStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.body.Close()
}

func (c *V1Client) call(ctx context.Context, method string, params, out any) error {
	response, err := c.client.callWithVersion(ctx, method, params, a2aProtocolVersion)
	if err != nil {
		return err
	}
	if response.Error != nil {
		return response.Error
	}
	data, err := json.Marshal(response.Result)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode %s result: %w", method, err)
	}
	return nil
}

// SendTask sends a task to the remote agent (synchronous).
func (c *Client) SendTask(ctx context.Context, req SendTaskRequest) (*Task, error) {
	resp, err := c.call(ctx, "tasks/send", req)
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, resp.Error
	}

	data, err := json.Marshal(resp.Result)
	if err != nil {
		return nil, err
	}

	var task Task
	if err := json.Unmarshal(data, &task); err != nil {
		return nil, fmt.Errorf("decode task: %w", err)
	}
	return &task, nil
}

// SendTaskSubscribe sends a task and subscribes to streaming updates via SSE.
func (c *Client) SendTaskSubscribe(ctx context.Context, req SendTaskRequest) (*TaskStream, error) {
	rpcReq := JSONRPCRequest{JSONRPC: "2.0", ID: c.nextID(), Method: "tasks/sendSubscribe"}
	params, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	rpcReq.Params = params

	body, err := json.Marshal(rpcReq)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	c.setAuthHeaders(httpReq)

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}

	if httpResp.StatusCode != http.StatusOK {
		httpResp.Body.Close()
		return nil, fmt.Errorf("sse: %d", httpResp.StatusCode)
	}

	stream := &TaskStream{
		ch:       make(chan *TaskUpdateEvent, 8),
		body:     httpResp.Body,
		cancel:   ctx,
		client:   c,
		taskID:   req.ID,
		maxRetry: c.maxRetries,
	}

	go stream.readLoop()
	return stream, nil
}

// GetTask retrieves the current state of a task.
func (c *Client) GetTask(ctx context.Context, req GetTaskRequest) (*Task, error) {
	resp, err := c.call(ctx, "tasks/get", req)
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, resp.Error
	}

	data, err := json.Marshal(resp.Result)
	if err != nil {
		return nil, err
	}

	var task Task
	if err := json.Unmarshal(data, &task); err != nil {
		return nil, fmt.Errorf("decode task: %w", err)
	}
	return &task, nil
}

// CancelTask cancels a running task.
func (c *Client) CancelTask(ctx context.Context, req CancelTaskRequest) (*Task, error) {
	resp, err := c.call(ctx, "tasks/cancel", req)
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, resp.Error
	}

	data, err := json.Marshal(resp.Result)
	if err != nil {
		return nil, err
	}

	var task Task
	if err := json.Unmarshal(data, &task); err != nil {
		return nil, fmt.Errorf("decode task: %w", err)
	}
	return &task, nil
}

// QueryTasks queries tasks by session ID or state.
func (c *Client) QueryTasks(ctx context.Context, req QueryTasksRequest) (*QueryTasksResult, error) {
	resp, err := c.call(ctx, "tasks/query", req)
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, resp.Error
	}

	data, err := json.Marshal(resp.Result)
	if err != nil {
		return nil, err
	}

	var result QueryTasksResult
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("decode query result: %w", err)
	}
	return &result, nil
}

// SetPushNotification configures push notifications for a task.
func (c *Client) SetPushNotification(ctx context.Context, req SetPushNotificationRequest) error {
	resp, err := c.call(ctx, "tasks/pushNotification/set", req)
	if err != nil {
		return err
	}
	if resp.Error != nil {
		return resp.Error
	}
	return nil
}

// GetPushNotification retrieves the push notification config for a task.
func (c *Client) GetPushNotification(ctx context.Context, taskID string) (*PushNotificationConfig, error) {
	resp, err := c.call(ctx, "tasks/pushNotification/get", map[string]string{"id": taskID})
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, resp.Error
	}

	data, err := json.Marshal(resp.Result)
	if err != nil {
		return nil, err
	}

	var cfg PushNotificationConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("decode push config: %w", err)
	}
	return &cfg, nil
}

// ResubscribeTask reconnects to an existing task's SSE stream, replaying
// historical events followed by live updates.
func (c *Client) ResubscribeTask(ctx context.Context, taskID string) (*TaskStream, error) {
	return c.resubscribe(ctx, taskID, "")
}

func (c *Client) resubscribe(ctx context.Context, taskID, lastEventID string) (*TaskStream, error) {
	rpcReq := JSONRPCRequest{JSONRPC: "2.0", ID: c.nextID(), Method: "tasks/resubscribe"}
	params, err := json.Marshal(map[string]string{"id": taskID})
	if err != nil {
		return nil, err
	}
	rpcReq.Params = params

	body, err := json.Marshal(rpcReq)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if lastEventID != "" {
		httpReq.Header.Set("Last-Event-ID", lastEventID)
	}
	c.setAuthHeaders(httpReq)

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}

	if httpResp.StatusCode != http.StatusOK {
		httpResp.Body.Close()
		return nil, fmt.Errorf("sse: %d", httpResp.StatusCode)
	}

	stream := &TaskStream{
		ch:       make(chan *TaskUpdateEvent, 8),
		body:     httpResp.Body,
		cancel:   ctx,
		client:   c,
		taskID:   taskID,
		maxRetry: c.maxRetries,
	}

	go stream.readLoop()
	return stream, nil
}

// ---------------------------------------------------------------------------
// Internal helpers
// ---------------------------------------------------------------------------

func (c *Client) call(ctx context.Context, method string, params any) (*JSONRPCResponse, error) {
	return c.callWithVersion(ctx, method, params, "")
}

func (c *Client) callWithVersion(ctx context.Context, method string, params any, version string) (*JSONRPCResponse, error) {
	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			backoff := c.retryBackoff * time.Duration(1<<uint(attempt-1))
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		rpcReq := JSONRPCRequest{JSONRPC: "2.0", ID: c.nextID(), Method: method}
		reqID := rpcReq.ID
		if params != nil {
			data, err := json.Marshal(params)
			if err != nil {
				return nil, err
			}
			rpcReq.Params = data
		}

		body, err := json.Marshal(rpcReq)
		if err != nil {
			return nil, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if version != "" {
			req.Header.Set("A2A-Version", version)
			c.setV1ExtensionHeader(req)
		}
		c.setAuthHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = err
			if !isRetryableError(err) {
				return nil, err
			}
			continue
		}

		if resp.StatusCode != http.StatusOK {
			respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			lastErr = fmt.Errorf("http %d: %s", resp.StatusCode, string(respBody))
			if isRetryableStatus(resp.StatusCode) {
				continue
			}
			return nil, lastErr
		}

		var rpcResp JSONRPCResponse
		if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
			resp.Body.Close()
			return nil, fmt.Errorf("decode response: %w", err)
		}
		resp.Body.Close()

		if rpcResp.ID != nil {
			if wantID, ok := reqID.(int64); ok {
				if !matchID(rpcResp.ID, wantID) {
					return nil, fmt.Errorf("response ID mismatch: want %v, got %v", reqID, rpcResp.ID)
				}
			}
		}

		return &rpcResp, nil
	}
	return nil, fmt.Errorf("after %d retries: %w", c.maxRetries, lastErr)
}

func (c *Client) setV1ExtensionHeader(req *http.Request) {
	if len(c.v1Extensions) > 0 {
		req.Header.Set("A2A-Extensions", strings.Join(c.v1Extensions, ","))
	}
}

func isRetryableError(err error) bool {
	if err == nil {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout() || netErr.Temporary()
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Timeout()
	}
	return false
}

func isRetryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func (c *Client) nextID() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.idCounter++
	return c.idCounter
}

func matchID(got any, want int64) bool {
	switch v := got.(type) {
	case float64:
		return v == float64(want)
	case int64:
		return v == want
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return false
		}
		return n == want
	case string:
		return v == fmt.Sprintf("%d", want)
	default:
		return false
	}
}

// ---------------------------------------------------------------------------
// TaskStream
// ---------------------------------------------------------------------------

// TaskStream receives SSE updates for a task with automatic reconnection.
type TaskStream struct {
	ch       chan *TaskUpdateEvent
	body     io.ReadCloser
	cancel   context.Context
	err      error
	mu       sync.Mutex
	lastID   string
	client   *Client
	taskID   string
	maxRetry int
	retryNum int
	closed   bool
}

// Recv returns the next task update event. Returns nil, false when done.
func (s *TaskStream) Recv() (*TaskUpdateEvent, bool) {
	ev, ok := <-s.ch
	return ev, ok
}

// Err returns any error that occurred during streaming.
func (s *TaskStream) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Close closes the stream.
func (s *TaskStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	body := s.body
	s.mu.Unlock()
	if s.cancel != nil {
		if c, ok := s.cancel.(interface{ Done() <-chan struct{} }); ok {
			_ = c
		}
	}
	if body != nil {
		return body.Close()
	}
	return nil
}

func (s *TaskStream) readLoop() {
	defer close(s.ch)
	s.mu.Lock()
	body := s.body
	s.mu.Unlock()
	defer body.Close()

	for {
		s.mu.Lock()
		body = s.body
		s.mu.Unlock()
		decoder := NewSSEDecoder(body)
		for {
			select {
			case <-s.cancel.Done():
				return
			default:
			}

			ev, err := decoder.Next()
			if err != nil {
				if s.tryReconnect() {
					break
				}
				s.mu.Lock()
				s.err = err
				s.mu.Unlock()
				return
			}
			if ev == nil {
				return
			}

			if ev.ID != "" {
				s.mu.Lock()
				s.lastID = ev.ID
				s.mu.Unlock()
			}

			var update TaskUpdateEvent
			if err := json.Unmarshal([]byte(ev.Data), &update); err != nil {
				s.mu.Lock()
				s.err = fmt.Errorf("decode sse event: %w", err)
				s.mu.Unlock()
				return
			}

			select {
			case s.ch <- &update:
				if update.Final {
					return
				}
			case <-s.cancel.Done():
				return
			}
		}
	}
}

func (s *TaskStream) tryReconnect() bool {
	if s.client == nil || s.taskID == "" {
		return false
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	lastID := s.lastID
	retries := s.maxRetry
	s.mu.Unlock()

	if retries <= 0 {
		return false
	}

	s.mu.Lock()
	s.maxRetry = retries - 1
	s.retryNum++
	attempt := s.retryNum
	s.mu.Unlock()

	s.body.Close()

	backoff := time.Duration(500<<min(attempt-1, 5)) * time.Millisecond
	if backoff > 30*time.Second {
		backoff = 30 * time.Second
	}
	select {
	case <-time.After(backoff):
	case <-s.cancel.Done():
		return false
	}

	rpcReq := JSONRPCRequest{JSONRPC: "2.0", ID: s.client.nextID(), Method: "tasks/resubscribe"}
	params, _ := json.Marshal(map[string]string{"id": s.taskID})
	rpcReq.Params = params

	body, err := json.Marshal(rpcReq)
	if err != nil {
		return false
	}

	httpReq, err := http.NewRequestWithContext(s.cancel, http.MethodPost, s.client.baseURL+"/", bytes.NewReader(body))
	if err != nil {
		return false
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if lastID != "" {
		httpReq.Header.Set("Last-Event-ID", lastID)
	}
	s.client.setAuthHeaders(httpReq)

	httpResp, err := s.client.httpClient.Do(httpReq)
	if err != nil {
		return false
	}

	if httpResp.StatusCode != http.StatusOK {
		httpResp.Body.Close()
		return false
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		httpResp.Body.Close()
		return false
	}
	s.body = httpResp.Body
	s.mu.Unlock()
	// Update the read loop's body via next reconnect iteration; current loop
	// exits because old body was closed above and will break out unless
	// reconnect succeeded. To keep streaming on the new body, return true and
	// have readLoop re-read s.body.
	return true
}

// ---------------------------------------------------------------------------
// SSE Decoder
// ---------------------------------------------------------------------------

// SSEEvent represents a single Server-Sent Event.
type SSEEvent struct {
	ID    string
	Event string
	Data  string
}

// SSEDecoder decodes a stream of Server-Sent Events.
type SSEDecoder struct {
	r *util.Reader
}

// NewSSEDecoder creates an SSE decoder from a reader.
func NewSSEDecoder(r io.Reader) *SSEDecoder {
	return &SSEDecoder{r: util.NewReader(r, 0, 0)}
}

// Next reads the next SSE event from the stream.
func (d *SSEDecoder) Next() (*SSEEvent, error) {
	ev, err := d.r.Next()
	if err != nil {
		return nil, err
	}
	return &SSEEvent{ID: ev.ID, Event: ev.Event, Data: ev.Data}, nil
}
