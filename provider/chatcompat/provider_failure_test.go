package chatcompat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

func TestHTTPFailurePreservesQuotaSubtypeAndRetryAfter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "90")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"code":"429","type":"limitation","message":"quota exhausted"}}`))
	}))
	defer server.Close()
	for _, protocol := range []APIProtocol{"", APIProtocolResponses} {
		for _, streaming := range []bool{false, true} {
			provider := New(Config{BaseURL: server.URL, Protocol: protocol})
			request := &agentcore.ProviderRequest{Model: "mock"}
			var err error
			if streaming {
				_, err = provider.Stream(context.Background(), request)
			} else {
				_, err = provider.Complete(context.Background(), request)
			}
			var failure *agentcore.ProviderFailure
			if !errors.As(err, &failure) || failure.ProviderFailureReason() != "billing" ||
				failure.ProviderStatusCode() != 429 || failure.ProviderErrorCode() != "429" || failure.ProviderErrorType() != "limitation" ||
				failure.ProviderRetryAfter() != 90*time.Second || failure.ProviderRetryable() {
				t.Fatalf("provider discarded structured error metadata: protocol=%s stream=%v error=%v", protocol, streaming, err)
			}
		}
	}
}
