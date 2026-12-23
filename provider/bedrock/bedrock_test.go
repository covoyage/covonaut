package bedrock

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash/crc32"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

func TestNew_RequiresRegion(t *testing.T) {
	_, err := New(Config{})
	if err == nil || err.Error() != "bedrock: region is required" {
		t.Fatalf("expected region error, got %v", err)
	}
}

func TestNew_RequiresCredentials(t *testing.T) {
	_, err := New(Config{Region: "us-east-1"})
	if err == nil || err.Error() != "bedrock: AWS credentials required" {
		t.Fatalf("expected credentials error, got %v", err)
	}
}

func TestNew_Success(t *testing.T) {
	p, err := New(Config{
		Region:    "us-east-1",
		AccessKey: "AKID",
		SecretKey: "secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	if p == nil {
		t.Fatal("expected non-nil provider")
	}
}

func TestBuildInferenceConfig(t *testing.T) {
	ic := buildInferenceConfig(&agentcore.ProviderRequest{})
	if len(ic) != 0 {
		t.Fatalf("expected empty, got %v", ic)
	}

	ic = buildInferenceConfig(&agentcore.ProviderRequest{
		MaxTokens:   100,
		Temperature: 0.5,
	})
	if ic["maxTokens"].(int64) != 100 {
		t.Fatalf("maxTokens = %v (type: %T)", ic["maxTokens"], ic["maxTokens"])
	}
	if ic["temperature"].(float64) != 0.5 {
		t.Fatalf("temperature = %v (type: %T)", ic["temperature"], ic["temperature"])
	}
}

func TestConvertMessages(t *testing.T) {
	msgs, system := convertMessages([]agentcore.Message{
		{Role: agentcore.RoleSystem, Content: "you are helpful"},
		{Role: agentcore.RoleUser, Content: "hello"},
		{Role: agentcore.RoleAssistant, Content: "hi there"},
	})
	if len(system) != 1 || system[0]["text"] != "you are helpful" {
		t.Fatalf("system = %+v", system)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}
	if msgs[0]["role"] != "user" || msgs[0]["content"].([]map[string]any)[0]["text"] != "hello" {
		t.Fatalf("msg[0] = %+v", msgs[0])
	}
	if msgs[1]["role"] != "assistant" {
		t.Fatalf("msg[1] role = %v", msgs[1]["role"])
	}
}

func TestBuildBody(t *testing.T) {
	body, err := buildBody(&agentcore.ProviderRequest{
		Model: "claude-3",
		Messages: []agentcore.Message{
			{Role: agentcore.RoleUser, Content: "hello"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	msgs, ok := parsed["messages"].([]any)
	if !ok || len(msgs) != 1 {
		t.Fatalf("messages = %+v", parsed["messages"])
	}
}

func TestExtractResponse(t *testing.T) {
	raw := json.RawMessage(`[
		{"text": "hello "},
		{"text": "world"}
	]`)
	text, blocks := extractResponse(raw)
	if text != "hello world" {
		t.Fatalf("text = %q", text)
	}
	if len(blocks) != 0 {
		t.Fatalf("expected 0 blocks, got %d", len(blocks))
	}
}

func TestExtractResponse_WithThinking(t *testing.T) {
	raw := json.RawMessage(`[
		{"reasoningContent": {"text": "thinking..."}},
		{"text": "answer"}
	]`)
	text, blocks := extractResponse(raw)
	if text != "answer" {
		t.Fatalf("text = %q", text)
	}
	if len(blocks) != 2 ||
		blocks[0].Kind != agentcore.BlockKindThinking || blocks[0].Text != "thinking..." ||
		blocks[1].Kind != agentcore.BlockKindText || blocks[1].Text != "answer" {
		t.Fatalf("blocks = %+v", blocks)
	}
}

func TestExtractResponse_Empty(t *testing.T) {
	text, blocks := extractResponse(nil)
	if text != "" || len(blocks) != 0 {
		t.Fatalf("expected empty, got text=%q blocks=%d", text, len(blocks))
	}
}

func TestExtractResponse_InvalidJSON(t *testing.T) {
	text, blocks := extractResponse(json.RawMessage(`not json`))
	if text != "" || len(blocks) != 0 {
		t.Fatalf("expected empty on invalid json, got text=%q", text)
	}
}

func TestSignerHelpers(t *testing.T) {
	if canonicalURI("/test") != "/test" {
		t.Fatal("canonicalURI failed")
	}
	if canonicalURI("") != "/" {
		t.Fatal("canonicalURI empty failed")
	}
	if canonicalQuery("a=1&b=2") != "a=1&b=2" {
		t.Fatal("canonicalQuery failed")
	}
	if canonicalQuery("") != "" {
		t.Fatal("canonicalQuery empty failed")
	}
	if sha256Hex([]byte("test")) != "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08" {
		t.Fatal("sha256Hex failed")
	}
	hmac := hmacSHA256([]byte("key"), []byte("data"))
	if len(hmac) != 32 {
		t.Fatal("hmacSHA256 length wrong")
	}
}

func TestInterface(t *testing.T) {
	var _ agentcore.Provider = (*bedrockProvider)(nil)
}

func TestSignRequestAt_CanonicalRequestAndHeaders(t *testing.T) {
	model := "anthropic.claude-3-5-sonnet-20241022-v2:0"
	rawURL := "https://bedrock-runtime.us-east-1.amazonaws.com/model/" + url.PathEscape(model) + "/converse?b=hello%20world&a=2&a=1"
	body := []byte(`{"messages":[]}`)
	req, err := http.NewRequest(http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "" // ensure signer falls back to req.URL.Host
	req.Header.Set("X-Custom", "  foo   bar  ")

	fixed := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	if err := signRequestAt(req, body, "AKID", "SECRET", "TOKEN", "us-east-1", fixed); err != nil {
		t.Fatal(err)
	}

	if got := req.URL.EscapedPath(); got != "/model/anthropic.claude-3-5-sonnet-20241022-v2%3A0/converse" {
		t.Fatalf("wire escaped path = %q", got)
	}
	if got := req.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := req.Header.Get("X-Amz-Date"); got != "20260501T120000Z" {
		t.Fatalf("X-Amz-Date = %q", got)
	}
	if got := req.Header.Get("X-Amz-Security-Token"); got != "TOKEN" {
		t.Fatalf("X-Amz-Security-Token = %q", got)
	}

	wantCanonicalHeaders := "" +
		"content-type:application/json\n" +
		"host:bedrock-runtime.us-east-1.amazonaws.com\n" +
		"x-amz-date:20260501T120000Z\n" +
		"x-amz-security-token:TOKEN\n" +
		"x-custom:foo bar\n"
	wantSignedHeaders := "content-type;host;x-amz-date;x-amz-security-token;x-custom"
	wantCanonicalReq := strings.Join([]string{
		"POST",
		"/model/anthropic.claude-3-5-sonnet-20241022-v2%253A0/converse",
		"a=1&a=2&b=hello%20world",
		wantCanonicalHeaders,
		wantSignedHeaders,
		sha256Hex(body),
	}, "\n")
	scope := "20260501/us-east-1/bedrock/aws4_request"
	sts := "AWS4-HMAC-SHA256\n20260501T120000Z\n" + scope + "\n" + sha256Hex([]byte(wantCanonicalReq))
	wantSig := hex.EncodeToString(hmacSHA256(deriveSigningKey("SECRET", "20260501", "us-east-1", "bedrock"), []byte(sts)))
	wantAuth := "AWS4-HMAC-SHA256 Credential=AKID/" + scope + ", SignedHeaders=" + wantSignedHeaders + ", Signature=" + wantSig

	if got := req.Header.Get("Authorization"); got != wantAuth {
		t.Fatalf("Authorization mismatch:\ngot:  %s\nwant: %s", got, wantAuth)
	}
}

func encodeEventStreamFrame(headers map[string]string, payload []byte) []byte {
	var hbuf bytes.Buffer
	for k, v := range headers {
		hbuf.WriteByte(byte(len(k)))
		hbuf.WriteString(k)
		hbuf.WriteByte(7) // string type
		_ = binary.Write(&hbuf, binary.BigEndian, uint16(len(v)))
		hbuf.WriteString(v)
	}
	headersLen := uint32(hbuf.Len())
	totalLen := 12 + headersLen + uint32(len(payload)) + 4

	var frame bytes.Buffer
	_ = binary.Write(&frame, binary.BigEndian, totalLen)
	_ = binary.Write(&frame, binary.BigEndian, headersLen)
	preludeCRC := crc32.ChecksumIEEE(frame.Bytes())
	_ = binary.Write(&frame, binary.BigEndian, preludeCRC)
	frame.Write(hbuf.Bytes())
	frame.Write(payload)
	msgCRC := crc32.ChecksumIEEE(frame.Bytes())
	_ = binary.Write(&frame, binary.BigEndian, msgCRC)
	return frame.Bytes()
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestConverseStream_BinaryEventStream(t *testing.T) {
	var stream bytes.Buffer
	stream.Write(encodeEventStreamFrame(
		map[string]string{":message-type": "event", ":event-type": "contentBlockDelta"},
		[]byte(`{"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"hmm"}}}`),
	))
	stream.Write(encodeEventStreamFrame(
		map[string]string{":message-type": "event", ":event-type": "contentBlockDelta"},
		[]byte(`{"contentBlockIndex":1,"delta":{"text":"hi "}}`),
	))
	stream.Write(encodeEventStreamFrame(
		map[string]string{":message-type": "event", ":event-type": "contentBlockStart"},
		[]byte(`{"contentBlockIndex":2,"start":{"toolUse":{"toolUseId":"tu_1","name":"lookup"}}}`),
	))
	stream.Write(encodeEventStreamFrame(
		map[string]string{":message-type": "event", ":event-type": "contentBlockDelta"},
		[]byte(`{"contentBlockIndex":2,"delta":{"toolUse":{"input":"{\"q\":\"go\"}"}}}`),
	))
	stream.Write(encodeEventStreamFrame(
		map[string]string{":message-type": "event", ":event-type": "contentBlockStop"},
		[]byte(`{"contentBlockIndex":2}`),
	))
	stream.Write(encodeEventStreamFrame(
		map[string]string{":message-type": "event", ":event-type": "messageStop"},
		[]byte(`{"stopReason":"tool_use"}`),
	))
	stream.Write(encodeEventStreamFrame(
		map[string]string{":message-type": "event", ":event-type": "metadata"},
		[]byte(`{"usage":{"inputTokens":10,"outputTokens":5,"totalTokens":15,"cacheReadInputTokens":4,"cacheWriteInputTokens":2}}`),
	))

	p := &bedrockProvider{
		accessKey: "AKID",
		secretKey: "SECRET",
		region:    "us-east-1",
		client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if !strings.Contains(r.URL.EscapedPath(), "%3A0") {
				t.Errorf("expected escaped model ID on wire, got %s", r.URL.EscapedPath())
			}
			return &http.Response{
				StatusCode: 200,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader(stream.Bytes())),
			}, nil
		})},
	}

	ch, err := p.Stream(context.Background(), &agentcore.ProviderRequest{
		Model:    "anthropic.claude-3-5-sonnet-20241022-v2:0",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "hello"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var text string
	var blocks []agentcore.ContentBlock
	var usage *agentcore.TokenUsage
	var finishReason string
	var done bool
	for sd := range ch {
		if sd.Err != nil {
			t.Fatalf("unexpected stream error: %v", sd.Err)
		}
		text += sd.Content
		blocks = agentcore.MergeContentBlocks(blocks, sd.Blocks...)
		if sd.Usage != nil {
			usage = sd.Usage
		}
		if sd.FinishReason != "" {
			finishReason = sd.FinishReason
		}
		if sd.Done {
			done = true
		}
	}

	if text != "hi " {
		t.Fatalf("text = %q", text)
	}
	if len(blocks) != 3 {
		t.Fatalf("blocks = %+v", blocks)
	}
	if blocks[0].Kind != agentcore.BlockKindThinking || blocks[0].Text != "hmm" {
		t.Fatalf("block[0] = %+v", blocks[0])
	}
	if blocks[1].Kind != agentcore.BlockKindText || blocks[1].Text != "hi " {
		t.Fatalf("block[1] = %+v", blocks[1])
	}
	if blocks[2].Kind != agentcore.BlockKindToolCall || blocks[2].ToolCallID != "tu_1" || blocks[2].Name != "lookup" || blocks[2].Arguments != `{"q":"go"}` {
		t.Fatalf("block[2] = %+v", blocks[2])
	}
	if !done || finishReason != "tool_calls" {
		t.Fatalf("done=%v finishReason=%q", done, finishReason)
	}
	if usage == nil || usage.PromptTokens != 16 || usage.CompletionTokens != 5 || usage.TotalTokens != 21 || usage.CacheReadTokens != 4 || usage.CacheWriteTokens != 2 {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestConverseStream_ExceptionFrameEmitsError(t *testing.T) {
	frame := encodeEventStreamFrame(
		map[string]string{":message-type": "exception", ":exception-type": "internalServerException"},
		[]byte(`{"message":"boom"}`),
	)
	p := &bedrockProvider{
		accessKey: "AKID",
		secretKey: "SECRET",
		region:    "us-east-1",
		client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader(frame)),
			}, nil
		})},
	}
	ch, err := p.Stream(context.Background(), &agentcore.ProviderRequest{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	var gotErr error
	for sd := range ch {
		if sd.Err != nil {
			gotErr = sd.Err
		}
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "internalServerException") || !strings.Contains(gotErr.Error(), "boom") {
		t.Fatalf("gotErr = %v", gotErr)
	}
}

func TestConverseStream_CorruptCRCEmitsError(t *testing.T) {
	frame := encodeEventStreamFrame(
		map[string]string{":message-type": "event", ":event-type": "contentBlockDelta"},
		[]byte(`{"delta":{"text":"hi"}}`),
	)
	frame[len(frame)-1] ^= 0xff
	p := &bedrockProvider{
		accessKey: "AKID",
		secretKey: "SECRET",
		region:    "us-east-1",
		client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader(frame)),
			}, nil
		})},
	}
	ch, err := p.Stream(context.Background(), &agentcore.ProviderRequest{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	var gotErr error
	for sd := range ch {
		if sd.Err != nil {
			gotErr = sd.Err
		}
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "crc mismatch") {
		t.Fatalf("gotErr = %v", gotErr)
	}
}
