package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

func urlTestServer() (*Server, formTestWriter) {
	writer := formTestWriter{requests: make(chan JSONRPCRequest, 8)}
	server := NewServer(ServerConfig{Writer: writer})
	server.clientCaps = &ClientCapabilities{Elicitation: &ElicitationCapabilities{URL: &struct{}{}}}
	return server, writer
}

func acceptTestURL(t *testing.T, server *Server, writer formTestWriter, sessionID, response string) (string, error) {
	t.Helper()
	done := make(chan struct {
		raw json.RawMessage
		err error
	}, 1)
	go func() {
		raw, err := server.requestURL(t.Context(), sessionID, "owned-call", "Authorize access", "https://workflow.example/connect?elicitationId=opaque-flow")
		done <- struct {
			raw json.RawMessage
			err error
		}{raw, err}
	}()
	request := <-writer.requests
	var params map[string]json.RawMessage
	if err := json.Unmarshal(request.Params, &params); err != nil {
		t.Fatal(err)
	}
	if request.Method != "elicitation/create" || string(params["mode"]) != `"url"` ||
		string(params["sessionId"]) != fmt.Sprintf("%q", sessionID) || string(params["toolCallId"]) != `"owned-call"` ||
		params["requestedSchema"] != nil || params["requestId"] != nil || len(params["elicitationId"]) == 0 {
		t.Fatalf("incorrect standard URL scope: %s", request.Params)
	}
	server.deliverClientResponse(request.ID, []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":%s}`, request.ID, response)))
	result := <-done
	var handle struct {
		ID string `json:"elicitationId"`
	}
	if result.err == nil {
		if err := json.Unmarshal(result.raw, &handle); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(result.raw, []byte("content")) || bytes.Contains(result.raw, []byte("workflow.example")) {
			t.Fatal("out-of-band data reached host result")
		}
	}
	return handle.ID, result.err
}

func TestURLElicitationNegotiationAndURLValidation(t *testing.T) {
	for _, capabilities := range []string{`{}`, `{"elicitation":null}`, `{"elicitation":{}}`, `{"elicitation":{"url":null,"form":{}}}`} {
		server, writer := urlTestServer()
		server.clientCaps = &ClientCapabilities{}
		if err := json.Unmarshal([]byte(capabilities), &server.clientCaps); err != nil {
			t.Fatal(err)
		}
		if _, err := server.requestURL(t.Context(), "owned", "", "Authorize", "https://workflow.example/connect"); err == nil || len(writer.requests) != 0 {
			t.Fatalf("unnegotiated URL request: %s", capabilities)
		}
	}
	for _, url := range []string{
		"file:///tmp/flow", "javascript:alert(1)", "https://user:pass@workflow.example/connect",
		"http://workflow.example/connect", "https://workflow.example/connect#fragment",
		"https://workflow.example/connect?access_token=fixture", "https://workflow.example/connect?email=user%40example.test",
		"https://workflow.example/connect?authorization=fixture", "https://workflow.example/connect?code=fixture",
		"https://workflow.example/connect?x=%0a", "https://workflow.example/connect?x=%xx",
	} {
		if err := validateElicitationURL(url); err == nil {
			t.Fatalf("unsafe URL accepted: %s", url)
		}
	}
	for _, url := range []string{
		"https://workflow.example/connect?elicitationId=opaque", "https://workflow.example/connect?state=opaque",
		"http://localhost:1234/connect", "http://127.0.0.1:1234/connect", "http://[::1]:1234/connect",
	} {
		if err := validateElicitationURL(url); err != nil {
			t.Fatalf("safe URL rejected: %s: %v", url, err)
		}
	}
}

func TestURLElicitationActionsDoNotReturnSecretsOrComplete(t *testing.T) {
	for _, test := range []struct {
		response string
		fail     bool
		accepted bool
	}{
		{`{"action":"accept"}`, false, true},
		{`{"action":"accept","content":null}`, false, true},
		{`{"action":"accept","_meta":{"client":"opaque"}}`, false, true},
		{`{"action":"decline","content":{"ignored":"fixture"}}`, false, false},
		{`{"action":"cancel","content":"ignored"}`, false, false},
		{`{"action":"accept","content":{}}`, true, false},
		{`{"action":"accept","content":{"access_token":"fixture-out-of-band"}}`, true, false},
		{`{"action":"invalid"}`, true, false},
		{`{"action":"accept","unexpected":true}`, true, false},
	} {
		t.Run(test.response, func(t *testing.T) {
			server, writer := urlTestServer()
			handle, err := acceptTestURL(t, server, writer, "owned", test.response)
			if (err != nil) != test.fail || (handle != "") != test.accepted {
				t.Fatalf("response: handle %q error %v", handle, err)
			}
			if len(writer.requests) != 0 {
				t.Fatal("consent produced a completion notification")
			}
			if !test.accepted && len(server.urlFlows) != 0 {
				t.Fatal("failed/declined URL remained outstanding")
			}
		})
	}
}

func TestURLElicitationCompletionIsolationCancellationAndDisconnect(t *testing.T) {
	server, writer := urlTestServer()
	other, otherWriter := urlTestServer()
	first, err := acceptTestURL(t, server, writer, "owned", `{"action":"accept"}`)
	if err != nil {
		t.Fatal(err)
	}
	second, err := acceptTestURL(t, server, writer, "other-session", `{"action":"accept"}`)
	if err != nil || first == second {
		t.Fatalf("outstanding IDs reused: %v", err)
	}
	if err := other.completeURL(t.Context(), "owned", first); err == nil || len(otherWriter.requests) != 0 {
		t.Fatal("completion crossed client connections")
	}
	if err := server.completeURL(t.Context(), "wrong-session", first); err == nil {
		t.Fatal("completion crossed sessions")
	}
	if err := server.completeURL(t.Context(), "owned", first); err != nil {
		t.Fatal(err)
	}
	notification := <-writer.requests
	if notification.Method != "elicitation/complete" || notification.ID != nil ||
		string(notification.Params) != fmt.Sprintf(`{"elicitationId":%q}`, first) {
		t.Fatalf("incorrect standard completion: %+v", notification)
	}
	if err := server.completeURL(t.Context(), "owned", first); err == nil {
		t.Fatal("completion reused")
	}
	server.clearURLs("owned", false)
	if err := server.completeURL(t.Context(), "other-session", second); err != nil {
		t.Fatal("cancelling another session invalidated flow", err)
	}
	<-writer.requests
	third, err := acceptTestURL(t, server, writer, "owned", `{"action":"accept"}`)
	if err != nil {
		t.Fatal(err)
	}
	server.clearURLs("owned", false)
	if err := server.completeURL(t.Context(), "owned", third); err == nil {
		t.Fatal("cancelled flow completed")
	}
	server.clearURLs("", true)
	if _, err := server.requestURL(t.Context(), "owned", "", "Authorize", "https://workflow.example/connect"); err == nil {
		t.Fatal("disconnected flow requested")
	}
}

func TestURLElicitationPendingCancellationAndBoundedState(t *testing.T) {
	server, writer := urlTestServer()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := server.requestURL(ctx, "owned", "", "Authorize", "https://workflow.example/connect")
		done <- err
	}()
	<-writer.requests
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || len(server.urlFlows) != 0 {
		t.Fatalf("pending URL cancellation: %v", err)
	}
	for i := range 64 {
		server.urlFlows[fmt.Sprint(i)] = urlFlow{sessionID: "owned", accepted: true}
	}
	if _, err := server.requestURL(t.Context(), "owned", "", "Authorize", "https://workflow.example/connect"); err == nil {
		t.Fatal("unbounded URL state")
	}
}

func TestURLElicitationAbandonmentAndInvalidCancelNeverComplete(t *testing.T) {
	server, writer := urlTestServer()
	id, err := acceptTestURL(t, server, writer, "owned", `{"action":"accept"}`)
	if err != nil {
		t.Fatal(err)
	}
	server.handleCancel(&JSONRPCRequest{Params: json.RawMessage(`{}`)})
	if len(server.urlFlows) != 1 {
		t.Fatal("invalid cancellation erased another session's flow")
	}
	server.abandonURL("wrong-session", id)
	if len(server.urlFlows) != 1 {
		t.Fatal("abandonment crossed sessions")
	}
	server.abandonURL("owned", id)
	if len(server.urlFlows) != 0 || len(writer.requests) != 0 {
		t.Fatal("abandonment retained state or forged completion")
	}
}
