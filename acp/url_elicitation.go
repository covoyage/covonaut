package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

type urlUnavailable struct{}

type urlFlow struct {
	sessionID string
	accepted  bool
}

func (urlUnavailable) Error() string { return "client does not support URL elicitation" }

var privateURLField = regexp.MustCompile(`(?i)^(email|phone|name|username|login_hint|id_token_hint|auth|authorization|code|signature|sig|key)$`)

func validateElicitationURL(raw string) error {
	if !utf8.ValidString(raw) || strings.IndexFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) >= 0 {
		return fmt.Errorf("URL elicitation requires a valid public workflow URL")
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return fmt.Errorf("URL elicitation requires an absolute URL without userinfo or fragments")
	}
	host := u.Hostname()
	if strings.Contains(u.Path, "@") {
		return fmt.Errorf("URL elicitation path cannot include personal data")
	}
	ip := net.ParseIP(host)
	if u.Scheme != "https" && !(u.Scheme == "http" && (host == "localhost" || ip != nil && ip.IsLoopback())) {
		return fmt.Errorf("URL elicitation requires HTTPS, except loopback development URLs")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return fmt.Errorf("invalid URL elicitation query")
	}
	for name, values := range query {
		if credentialField.MatchString(name) || privateURLField.MatchString(name) {
			return fmt.Errorf("URL elicitation cannot include credentials, personal data or pre-authenticated access")
		}
		for _, value := range values {
			if strings.Contains(value, "@") || strings.IndexFunc(value, unicode.IsControl) >= 0 {
				return fmt.Errorf("URL elicitation query contains unsafe data")
			}
		}
	}
	return nil
}

func (s *Server) requestURL(ctx context.Context, sessionID, toolCallID, message, url string) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if sessionID == "" || strings.TrimSpace(message) == "" || !utf8.ValidString(message) {
		return nil, fmt.Errorf("URL elicitation requires an owned session and message")
	}
	if err := validateElicitationURL(url); err != nil {
		return nil, err
	}
	s.clientCapsMu.RLock()
	supported := s.clientCaps != nil && s.clientCaps.Elicitation != nil && s.clientCaps.Elicitation.URL != nil
	s.clientCapsMu.RUnlock()
	if !supported {
		return nil, urlUnavailable{}
	}
	id := fmt.Sprintf("covo-url-%d", s.nextURLID.Add(1))
	s.urlMu.Lock()
	if s.urlClosed || len(s.urlFlows) >= 64 {
		s.urlMu.Unlock()
		return nil, fmt.Errorf("URL elicitation connection is closed or has too many outstanding interactions")
	}
	if s.urlFlows == nil {
		s.urlFlows = make(map[string]urlFlow)
	}
	s.urlFlows[id] = urlFlow{sessionID: sessionID}
	s.urlMu.Unlock()
	accepted := false
	defer func() {
		if !accepted {
			s.urlMu.Lock()
			delete(s.urlFlows, id)
			s.urlMu.Unlock()
		}
	}()
	raw, err := s.sendRequestContext(ctx, "elicitation/create", CreateElicitationParams{
		SessionID: sessionID, ToolCallID: toolCallID, Mode: "url", Message: message, URL: url, ElicitationID: id,
	}, 0)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var result struct {
		Action  string          `json:"action"`
		Content json.RawMessage `json:"content"`
		Meta    json.RawMessage `json:"_meta"`
	}
	if err := decodeForm(raw, &result); err != nil {
		return nil, fmt.Errorf("invalid URL elicitation response")
	}
	switch result.Action {
	case "accept":
		if len(result.Content) != 0 && !bytes.Equal(bytes.TrimSpace(result.Content), []byte("null")) {
			return nil, fmt.Errorf("URL elicitation must not return out-of-band data")
		}
		s.urlMu.Lock()
		_, outstanding := s.urlFlows[id]
		if outstanding && !s.urlClosed {
			s.urlFlows[id] = urlFlow{sessionID: sessionID, accepted: true}
			accepted = true
		}
		s.urlMu.Unlock()
		if !accepted {
			return nil, fmt.Errorf("URL elicitation was invalidated")
		}
	case "decline", "cancel":
	default:
		return nil, fmt.Errorf("invalid URL elicitation action")
	}
	handle := ""
	if accepted {
		handle = id
	}
	return json.Marshal(struct {
		Action string `json:"action"`
		ID     string `json:"elicitationId,omitempty"`
	}{Action: result.Action, ID: handle})
}

func (s *Server) completeURL(ctx context.Context, sessionID, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.urlMu.Lock()
	defer s.urlMu.Unlock()
	owner, ok := s.urlFlows[id]
	if !ok || !owner.accepted || owner.sessionID != sessionID || s.urlClosed {
		return fmt.Errorf("unknown, unaccepted or invalidated URL elicitation")
	}
	if err := s.writeNotificationChecked("elicitation/complete", ElicitationCompleteParams{ElicitationID: id}); err != nil {
		return fmt.Errorf("write URL completion: %w", err)
	}
	delete(s.urlFlows, id)
	return nil
}

func (s *Server) clearURLs(sessionID string, closeConnection bool) {
	s.urlMu.Lock()
	defer s.urlMu.Unlock()
	if closeConnection {
		s.urlClosed = true
	}
	for id, owner := range s.urlFlows {
		if sessionID == "" || owner.sessionID == sessionID {
			delete(s.urlFlows, id)
		}
	}
}

func (s *Server) abandonURL(sessionID, id string) {
	s.urlMu.Lock()
	defer s.urlMu.Unlock()
	if flow, ok := s.urlFlows[id]; ok && flow.sessionID == sessionID {
		delete(s.urlFlows, id)
	}
}
