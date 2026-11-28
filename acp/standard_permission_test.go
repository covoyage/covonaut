package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"
)

type standardPermissionAgent struct {
	*coreAgentInstance
	request func(context.Context, string, string, any) bool
	allowed chan bool
}

func (a *standardPermissionAgent) SetPermissionRequesterContext(fn func(context.Context, string, string, any) bool) {
	a.request = fn
}
func (a *standardPermissionAgent) Run(ctx context.Context, _ string) (string, error) {
	a.allowed <- a.request(ctx, "call-fixture", "bash", map[string]string{"command": "fixture"})
	return "", ctx.Err()
}

func TestStandardPermissionCancellationAndUnofferedGrant(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(map[bool]string{false: "unoffered-grant", true: "cancel-wait"}[cancelled], func(t *testing.T) {
			manager := NewSessionManager(SessionManagerConfig{AgentFactory: &coreAgentFactory{}})
			state, err := manager.CreateSession(t.TempDir(), "session")
			if err != nil {
				t.Fatal(err)
			}
			defer manager.Cleanup()
			instance := &standardPermissionAgent{coreAgentInstance: &coreAgentInstance{core: state.Agent.Core()}, allowed: make(chan bool, 1)}
			state.Agent = instance
			output := &lockedBuffer{}
			server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
			server.handlePrompt(context.Background(), &JSONRPCRequest{ID: 1, Params: json.RawMessage(`{"sessionId":"session","prompt":[{"type":"text","text":"run"}]}`)})
			deadline := time.Now().Add(time.Second)
			for !bytes.Contains(output.Bytes(), []byte("session/request_permission")) {
				if time.Now().After(deadline) {
					t.Fatal("permission request not sent")
				}
				time.Sleep(time.Millisecond)
			}
			if cancelled {
				server.handleCancel(&JSONRPCRequest{Params: json.RawMessage(`{"sessionId":"session"}`)})
			} else {
				server.deliverClientResponse("acp-out-1", []byte(`{"jsonrpc":"2.0","id":"acp-out-1","result":{"outcome":{"outcome":"selected","optionId":"allow_always"}}}`))
			}
			select {
			case allowed := <-instance.allowed:
				if allowed {
					t.Fatal("unoffered/cancelled request granted")
				}
			case <-time.After(time.Second):
				t.Fatal("permission wait did not stop")
			}
			server.prompts.Wait()
			if cancelled && !bytes.Contains(output.Bytes(), []byte(`"stopReason":"cancelled"`)) {
				t.Fatalf("cancellation lost: %s", output.Bytes())
			}
		})
	}
}
