package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

type formTestWriter struct{ requests chan JSONRPCRequest }

func (w formTestWriter) Write(data []byte) (int, error) {
	var request JSONRPCRequest
	if err := json.Unmarshal(data, &request); err != nil {
		return 0, err
	}
	w.requests <- request
	return len(data), nil
}

func TestFormElicitationNegotiationAndSensitiveGuard(t *testing.T) {
	for _, capabilities := range []string{`{}`, `{"elicitation":null}`, `{"elicitation":{}}`, `{"elicitation":{"form":null,"url":{}}}`} {
		var caps ClientCapabilities
		if err := json.Unmarshal([]byte(capabilities), &caps); err != nil {
			t.Fatal(err)
		}
		output := &lockedBuffer{}
		server := NewServer(ServerConfig{Writer: output})
		server.clientCaps = &caps
		_, err := server.requestForm(t.Context(), "session", "", "Choose scope", json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}}}`))
		var unavailable interface{ ElicitationUnavailable() bool }
		if !errors.As(err, &unavailable) || !unavailable.ElicitationUnavailable() || len(output.Bytes()) != 0 {
			t.Fatalf("unsupported mode requested or failed unsafely: %s %v", capabilities, err)
		}
		_, err = server.requestForm(t.Context(), "session", "", "Enter an API key", json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}}}`))
		if err == nil || errors.As(err, &unavailable) || len(output.Bytes()) != 0 {
			t.Fatal("sensitive question was sent or downgraded to a default")
		}
	}
	for _, schema := range []string{
		`{"type":"object","properties":{"password":{"type":"string"}}}`,
		`{"type":"object","properties":{"answer":{"type":"object","properties":{}}}}`,
		`{"type":"object","properties":{"answer":{"type":"string","pattern":"["}}}`,
		`{"type":"object","properties":{"answer":{"type":"string","enum":["A"],"default":"B"}}}`,
		`{"type":"object","properties":{"answer":{"type":"array","items":{"type":"string"}}}}`,
		`{"type":"object","properties":{"answer":{"type":"string","unsupportedConstraint":true}}}`,
		`{"type":"object","properties":{"answer":{"type":"string","oneOf":[{"title":"Missing value"}]}}}`,
		`{"type":"object","properties":{"answer":{"type":"string","oneOf":[{"const":"A"},{"const":"A"}]}}}`,
	} {
		output := &lockedBuffer{}
		server := NewServer(ServerConfig{Writer: output})
		server.clientCaps = &ClientCapabilities{Elicitation: &ElicitationCapabilities{Form: &struct{}{}}}
		if _, err := server.requestForm(t.Context(), "session", "", "Choose scope", json.RawMessage(schema)); err == nil || len(output.Bytes()) != 0 {
			t.Fatalf("invalid or sensitive schema was sent: %s", schema)
		}
	}
}

func TestFormElicitationResponseValidationAndScope(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string","oneOf":[{"const":"A","title":"Choice A"}]}}}`)
	for _, test := range []struct {
		response string
		rejected bool
	}{
		{`{"action":"accept","content":{"answer":"A"}}`, false},
		{`{"action":"accept"}`, false},
		{`{"action":"accept","content":null}`, false},
		{`{"action":"decline","content":"ignored"}`, false},
		{`{"action":"cancel","content":{"irrelevant":true}}`, false},
		{`{"action":"accept","content":{"answer":"B"}}`, true},
		{`{"action":"accept","content":{"answer":null}}`, true},
		{`{"action":"accept","content":{"answer":1}}`, true},
		{`{"action":"accept","content":{"undeclared":"A"}}`, true},
		{`{"action":"accept","content":[]}`, true},
		{`{"action":"unknown"}`, true},
	} {
		t.Run(test.response, func(t *testing.T) {
			writer := formTestWriter{requests: make(chan JSONRPCRequest, 1)}
			server := NewServer(ServerConfig{Writer: writer})
			server.clientCaps = &ClientCapabilities{Elicitation: &ElicitationCapabilities{Form: &struct{}{}}}
			done := make(chan error, 1)
			go func() {
				raw, err := server.requestForm(t.Context(), "owned-session", "owned-call", "Choose scope", schema)
				if err == nil && (bytes.Contains(raw, []byte("ignored")) || bytes.Contains(raw, []byte("irrelevant"))) {
					err = errors.New("non-accept content retained")
				}
				done <- err
			}()
			request := <-writer.requests
			var params CreateElicitationParams
			if err := json.Unmarshal(request.Params, &params); err != nil {
				t.Fatal(err)
			}
			if request.Method != "elicitation/create" || params.Mode != "form" || params.SessionID != "owned-session" || params.ToolCallID != "owned-call" {
				t.Fatalf("incorrect standard scope: %s", request.Params)
			}
			server.deliverClientResponse("wrong-id", []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":"wrong-id","result":%s}`, test.response)))
			server.deliverClientResponse(request.ID, []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":%s}`, request.ID, test.response)))
			server.deliverClientResponse(request.ID, []byte(`{"jsonrpc":"2.0","result":{"action":"accept"}}`))
			select {
			case err := <-done:
				if (err != nil) != test.rejected {
					t.Fatalf("answer validation: %s %v", test.response, err)
				}
			case <-time.After(time.Second):
				t.Fatal("response delivery blocked")
			}
		})
	}
}

func TestFormConstraintsAreValidatedWithoutCoercion(t *testing.T) {
	var schema formSchema
	if err := decodeForm(json.RawMessage(`{"type":"object","properties":{
		"text":{"type":"string","minLength":2,"maxLength":3,"pattern":"^[a-z]+$"},
		"count":{"type":"integer","minimum":1,"maximum":3},
		"enabled":{"type":"boolean"},
		"choices":{"type":"array","items":{"anyOf":[{"const":"A"},{"const":"B"}]},"minItems":1,"maxItems":2}
	},"required":["text","count","enabled","choices"]}`), &schema); err != nil {
		t.Fatal(err)
	}
	if err := schema.validate(); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{
		`{}`, `{"text":"a","count":1,"enabled":true,"choices":["A"]}`,
		`{"text":"AB","count":1,"enabled":true,"choices":["A"]}`,
		`{"text":"ab","count":1.5,"enabled":true,"choices":["A"]}`,
		`{"text":"ab","count":4,"enabled":true,"choices":["A"]}`,
		`{"text":"ab","count":"1","enabled":true,"choices":["A"]}`,
		`{"text":"ab","count":1,"enabled":"true","choices":["A"]}`,
		`{"text":"ab","count":1,"enabled":true,"choices":["A","A"]}`,
		`{"text":"ab","count":1,"enabled":true,"choices":["C"]}`,
	} {
		if err := schema.validateAnswer(json.RawMessage(content)); err == nil {
			t.Fatalf("invalid answer accepted: %s", content)
		}
	}
	if err := schema.validateAnswer(json.RawMessage(`{"text":"abc","count":3,"enabled":false,"choices":["A","B"]}`)); err != nil {
		t.Fatal(err)
	}
}

func TestFormWaitStopsOnCancellationAndOutboundEncodeErrors(t *testing.T) {
	writer := formTestWriter{requests: make(chan JSONRPCRequest, 1)}
	server := NewServer(ServerConfig{Writer: writer})
	server.clientCaps = &ClientCapabilities{Elicitation: &ElicitationCapabilities{Form: &struct{}{}}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := server.requestForm(ctx, "session", "", "Choose scope", json.RawMessage(`{"type":"object","properties":{}}`))
		done <- err
	}()
	<-writer.requests
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("form wait swallowed cancellation: %v", err)
	}
	if _, err := server.sendRequestContext(t.Context(), "fixture", make(chan int), 0); err == nil || len(writer.requests) != 0 {
		t.Fatal("invalid parameters were sent as an empty client request")
	}
	server.pendingMu.Lock()
	defer server.pendingMu.Unlock()
	if len(server.pending) != 0 {
		t.Fatal("cancelled request retained pending state")
	}
}

func TestFormResponsesAreConnectionLocal(t *testing.T) {
	writers := []formTestWriter{{requests: make(chan JSONRPCRequest, 1)}, {requests: make(chan JSONRPCRequest, 1)}}
	servers := []*Server{NewServer(ServerConfig{Writer: writers[0]}), NewServer(ServerConfig{Writer: writers[1]})}
	done := []chan error{make(chan error, 1), make(chan error, 1)}
	var requests []JSONRPCRequest
	for i, server := range servers {
		server.clientCaps = &ClientCapabilities{Elicitation: &ElicitationCapabilities{Form: &struct{}{}}}
		go func() {
			_, err := server.requestForm(t.Context(), "same-session", "", "Choose scope", json.RawMessage(`{"type":"object","properties":{}}`))
			done[i] <- err
		}()
		requests = append(requests, <-writers[i].requests)
	}
	response := []byte(`{"jsonrpc":"2.0","id":"acp-out-1","result":{"action":"accept","content":{}}}`)
	servers[0].deliverClientResponse(requests[0].ID, response)
	if err := <-done[0]; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done[1]:
		t.Fatalf("another connection consumed the answer: %v", err)
	default:
	}
	servers[1].deliverClientResponse(requests[1].ID, response)
	if err := <-done[1]; err != nil {
		t.Fatal(err)
	}
}

func TestFormElicitationAllowsClosedCredentialWordedChoicesOnly(t *testing.T) {
	writer := formTestWriter{requests: make(chan JSONRPCRequest, 2)}
	server := NewServer(ServerConfig{Writer: writer})
	server.clientCaps = &ClientCapabilities{Elicitation: &ElicitationCapabilities{Form: &struct{}{}}}

	closedChoice := json.RawMessage(`{"type":"object","properties":{"auth_token_type":{"type":"string","oneOf":[{"const":"jwt","title":"JWT Token"},{"const":"oauth","title":"OAuth"}]},"rotate_secret":{"type":"boolean"}}}`)
	done := make(chan error, 1)
	go func() {
		_, err := server.requestForm(t.Context(), "session", "", "Which token format should we use?", closedChoice)
		done <- err
	}()
	req := <-writer.requests
	server.deliverClientResponse(req.ID, []byte(`{"jsonrpc":"2.0","id":"acp-out-1","result":{"action":"accept","content":{"auth_token_type":"jwt","rotate_secret":true}}}`))
	if err := <-done; err != nil {
		t.Fatalf("closed choice with credential wording should be allowed: %v", err)
	}

	// Mixing a closed choice with a free-text field under a credential-worded prompt must still be rejected.
	mixed := json.RawMessage(`{"type":"object","properties":{"auth_token_type":{"type":"string","oneOf":[{"const":"jwt"}]},"response_custom":{"type":"string"}}}`)
	if _, err := server.requestForm(t.Context(), "session", "", "Which token format should we use?", mixed); err == nil {
		t.Fatal("mixed free-text form with credential wording must be rejected")
	}
}

