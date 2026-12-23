package agui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/covoyage/covonaut/pkg/util"
	"io"
	"net/http"
	"strings"
	"time"
)

const maxCapabilitiesResponseBytes = 4 << 20 // 4 MiB

// StreamEvent represents one parsed SSE frame received from an AG-UI server.
type StreamEvent struct {
	Type EventType
	Raw  json.RawMessage
	Err  error
}

// Client consumes an AG-UI HTTP/SSE endpoint.
type Client struct {
	endpoint   string
	httpClient *http.Client
	headers    http.Header
}

// ClientOption configures an AG-UI Client.
type ClientOption func(*Client)

func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

func WithHeader(key, value string) ClientOption {
	return func(c *Client) {
		c.headers.Set(key, value)
	}
}

// NewClient creates an AG-UI client pointing at endpoint (e.g. "https://host/agui").
func NewClient(endpoint string, opts ...ClientOption) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 30 * time.Second
	c := &Client{
		endpoint:   strings.TrimRight(endpoint, "/"),
		httpClient: &http.Client{Transport: transport, CheckRedirect: util.StripAuthOnCrossHostRedirect},
		headers:    make(http.Header),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Capabilities fetches the server's advertised AgentCapabilities via GET.
func (c *Client) Capabilities(ctx context.Context) (*AgentCapabilities, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint, nil)
	if err != nil {
		return nil, err
	}
	c.applyHeaders(req)
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, fmt.Errorf("agui capabilities HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var caps AgentCapabilities
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxCapabilitiesResponseBytes)).Decode(&caps); err != nil {
		return nil, fmt.Errorf("decode agui capabilities: %w", err)
	}
	return &caps, nil
}

// Run posts RunAgentInput to the AG-UI endpoint and streams parsed SSE events.
func (c *Client) Run(ctx context.Context, input RunAgentInput) (<-chan StreamEvent, error) {
	payload, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	c.applyHeaders(req)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		return nil, fmt.Errorf("agui run HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	out := make(chan StreamEvent, 16)
	go func() {
		defer close(out)
		defer resp.Body.Close()
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

		var eventName string
		var dataLines []string
		flush := func() bool {
			if len(dataLines) == 0 {
				eventName = ""
				return true
			}
			raw := []byte(strings.Join(dataLines, "\n"))
			dataLines = dataLines[:0]
			evType := EventType(eventName)
			eventName = ""
			if evType == "" {
				var base BaseEvent
				if err := json.Unmarshal(raw, &base); err == nil {
					evType = base.Type
				}
			}
			select {
			case out <- StreamEvent{Type: evType, Raw: json.RawMessage(raw)}:
				return true
			case <-ctx.Done():
				return false
			}
		}

		for scanner.Scan() {
			line := strings.TrimRight(scanner.Text(), "\r")
			if line == "" {
				if !flush() {
					return
				}
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			if v, ok := strings.CutPrefix(line, "event:"); ok {
				eventName = strings.TrimSpace(v)
			} else if v, ok := strings.CutPrefix(line, "data:"); ok {
				dataLines = append(dataLines, strings.TrimPrefix(v, " "))
			}
		}
		if len(dataLines) > 0 {
			flush()
		}
		if err := scanner.Err(); err != nil && ctx.Err() == nil {
			select {
			case out <- StreamEvent{Err: err}:
			case <-ctx.Done():
			}
		}
	}()
	return out, nil
}

func (c *Client) applyHeaders(req *http.Request) {
	for k, vals := range c.headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
}
