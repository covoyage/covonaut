package agentcore

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

func TestEstimateTokens(t *testing.T) {
	if got := EstimateTokens(""); got != 0 {
		t.Fatalf("empty got %d", got)
	}
	if got := EstimateTokens("hello"); got != 2 {
		t.Fatalf("'hello' got %d", got)
	}
	// 1000 chars / 4 = 250 tokens
	s := string(make([]byte, 1000))
	if got := EstimateTokens(s); got != 250 {
		t.Fatalf("1000 chars got %d", got)
	}
}

func TestEstimateMessageTokens(t *testing.T) {
	msg := Message{
		Role:    RoleUser,
		Content: "hello world",
	}
	tokens := EstimateMessageTokens(msg)
	if tokens <= 0 {
		t.Fatalf("expected positive token count, got %d", tokens)
	}
	// 4 (overhead) + 3 ('hello world' = 11/4 = 2.75 -> 3) = 7
	if tokens != 7 {
		t.Fatalf("expected 7 tokens, got %d", tokens)
	}
}

func TestEstimateMessageTokensWithToolCalls(t *testing.T) {
	msg := Message{
		Role: RoleAssistant,
		ToolCalls: []ToolCall{
			{Name: "get_weather", Arguments: `{"city":"london"}`},
		},
	}
	tokens := EstimateMessageTokens(msg)
	if tokens <= 0 {
		t.Fatalf("expected positive token count, got %d", tokens)
	}
}

func TestEstimateMessagesTokens(t *testing.T) {
	msgs := []Message{
		{Role: RoleUser, Content: "hi"},
		{Role: RoleAssistant, Content: "hello there"},
	}
	tokens := EstimateMessagesTokens(msgs)
	if tokens <= 0 {
		t.Fatalf("expected positive token count, got %d", tokens)
	}
}

func TestEstimateToolDefinitionsTokens(t *testing.T) {
	tokens := EstimateToolDefinitionsTokens(nil)
	if tokens != 0 {
		t.Fatalf("expected 0 for nil, got %d", tokens)
	}

	tokens = EstimateToolDefinitionsTokens([]ToolDefinition{})
	if tokens != 0 {
		t.Fatalf("expected 0 for empty, got %d", tokens)
	}

	defs := []ToolDefinition{
		{
			Name:        "get_weather",
			Description: "Get weather for a city",
			Parameters:  map[string]any{"type": "object"},
		},
	}
	tokens = EstimateToolDefinitionsTokens(defs)
	if tokens <= 0 {
		t.Fatalf("expected positive token count, got %d", tokens)
	}
}

func TestEstimateMessageTokensImageDataURLUsesHeaderDimensionsNotBase64Length(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 1920, 1080))
	img.Set(0, 0, color.NRGBA{R: 12, G: 34, B: 56, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	// Append 512 KiB of trailing bytes after IEND so naive base64 len/4 would explode
	// while header-only DecodeConfig reads just IHDR.
	pngBytes := append(pngBuf.Bytes(), bytes.Repeat([]byte{0x42}, 512*1024)...)
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)

	msg := Message{
		Role:    RoleUser,
		Content: "inspect screenshot",
		Blocks: []ContentBlock{
			{Kind: BlockKindText, Text: "inspect screenshot"},
			{Kind: BlockKindImage, URL: dataURL, MediaType: "image/png"},
			{Kind: BlockKindText, Text: strings.Repeat("ui-only ", 500), Audience: []Role{RoleUser}},
		},
	}

	// 1920/32 = 60, ceil(1080/32) = 34 -> 2040 image tokens.
	got := EstimateMessageTokens(msg)
	want := int64(4) + EstimateTokens("inspect screenshot") + 60*34
	if got != want {
		t.Fatalf("EstimateMessageTokens = %d, want %d (must not count base64 length or user-only audience)", got, want)
	}

	summary := MessageStringForSummary(msg)
	if strings.Contains(summary, "iVBOR") || len(summary) > 256 {
		t.Fatalf("MessageStringForSummary leaked raw base64 payload (len=%d): %q", len(summary), summary[:min(len(summary), 120)])
	}
	if !strings.Contains(summary, "[image: image/png]") {
		t.Fatalf("expected compact image placeholder in summary, got %q", summary)
	}
}

func TestEstimateImageTokensWebPAndFallbacks(t *testing.T) {
	// Construct a minimal 30-byte VP8X WebP header for 640x480 (20 * 15 = 300 patches).
	hdr := make([]byte, 30)
	copy(hdr[0:4], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:8], 22)
	copy(hdr[8:12], "WEBP")
	copy(hdr[12:16], "VP8X")
	wMinus1, hMinus1 := 640-1, 480-1
	hdr[24], hdr[25], hdr[26] = byte(wMinus1), byte(wMinus1>>8), byte(wMinus1>>16)
	hdr[27], hdr[28], hdr[29] = byte(hMinus1), byte(hMinus1>>8), byte(hMinus1>>16)

	webpBlock := ContentBlock{
		Kind: BlockKindImage,
		URL:  "data:image/webp;base64," + base64.RawStdEncoding.EncodeToString(hdr),
	}
	if got := EstimateImageTokens(webpBlock); got != 20*15 {
		t.Fatalf("WebP 640x480 tokens = %d, want 300", got)
	}

	// Tiny 1x1 PNG clamps to minImageTokenEstimate (85).
	tiny := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	var tinyBuf bytes.Buffer
	if err := png.Encode(&tinyBuf, tiny); err != nil {
		t.Fatal(err)
	}
	tinyBlock := ContentBlock{
		Kind: BlockKindImage,
		URL:  "data:image/png;base64," + base64.StdEncoding.EncodeToString(tinyBuf.Bytes()),
	}
	if got := EstimateImageTokens(tinyBlock); got != minImageTokenEstimate {
		t.Fatalf("tiny PNG tokens = %d, want %d", got, minImageTokenEstimate)
	}

	// Remote URL and unreadable data URL fall back to imageTokenEstimate (1600).
	if got := EstimateImageTokens(ContentBlock{Kind: BlockKindImage, URL: "https://example.com/a.png"}); got != imageTokenEstimate {
		t.Fatalf("remote URL tokens = %d, want %d", got, imageTokenEstimate)
	}
	if got := EstimateImageTokens(ContentBlock{Kind: BlockKindImage, URL: "data:image/png;base64,not-an-image"}); got != imageTokenEstimate {
		t.Fatalf("invalid data URL tokens = %d, want %d", got, imageTokenEstimate)
	}
	if got := EstimateImageTokens(ContentBlock{Kind: BlockKindImage}); got != 0 {
		t.Fatalf("empty image block tokens = %d, want 0", got)
	}
}
