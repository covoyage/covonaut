package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
)

type standardAuthProvider struct {
	err    error
	called bool
}

func (*standardAuthProvider) AuthMethods() []any {
	return []any{AuthMethodAgent{ID: "configured", Name: "Configured runtime"}}
}
func (a *standardAuthProvider) Authenticate(ctx context.Context, _ string) error {
	a.called = true
	if err := ctx.Err(); err != nil {
		return err
	}
	return a.err
}

func TestStandardAuthenticationDoesNotFabricateSuccess(t *testing.T) {
	for _, kind := range []string{"unknown", "failed", "success"} {
		t.Run(kind, func(t *testing.T) {
			auth := &standardAuthProvider{}
			if kind == "failed" {
				auth.err = errors.New("credentials unavailable")
			}

			method := "configured"
			if kind == "unknown" {
				method = "not-advertised"
			}
			output := &lockedBuffer{}
			server := NewServer(ServerConfig{AuthProvider: auth, Writer: output})
			params, err := json.Marshal(AuthenticateParams{MethodID: method})
			if err != nil {
				t.Fatal(err)
			}
			server.handleAuthenticate(&JSONRPCRequest{ID: 1, Params: params})
			failed := bytes.Contains(output.Bytes(), []byte(`"error"`))
			if failed != (kind != "success") {
				t.Fatalf("incorrect auth outcome: %s", output.Bytes())
			}
			if kind == "unknown" && auth.called {
				t.Fatal("unknown method reached authentication")
			}
		})
	}
}

func TestUnknownNotificationsDoNotProduceResponses(t *testing.T) {
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{Writer: output})
	server.handleRequest(context.Background(), &JSONRPCRequest{Method: "_example/telemetry"})
	if len(output.Bytes()) != 0 {
		t.Fatalf("notification produced a response: %s", output.Bytes())
	}
}
