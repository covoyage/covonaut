package agentcore

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"strings"
)

const (
	imagePatchSize            = 32
	minImageTokenEstimate     = 85
	maxImageTokenEstimate     = 10000
	maxImageHeaderDecodeBytes = 64 * 1024
)

// EstimateTokens returns a rough token count using the chars/4 heuristic.
func EstimateTokens(text string) int64 {
	return estimateBytesTokens(int64(len(text)))
}

func estimateBytesTokens(byteCount int64) int64 {
	if byteCount <= 0 {
		return 0
	}
	return (byteCount + 3) / 4
}

// dataURLMediaType extracts the media type from a data: URL header without
// scanning or copying the encoded payload.
func dataURLMediaType(rawURL string) (string, bool) {
	if len(rawURL) < 6 || !strings.EqualFold(rawURL[:5], "data:") {
		return "", false
	}
	headerWindow := rawURL[:min(len(rawURL), 256)]
	comma := strings.IndexByte(headerWindow, ',')
	if comma < 0 {
		return "", false
	}
	meta := rawURL[5:comma]
	media, _, _ := strings.Cut(meta, ";")
	media = strings.TrimSpace(media)
	if media == "" {
		media = "application/octet-stream"
	}
	return media, true
}

// EstimateImageTokens estimates vision input tokens for an image block.
// For inline base64 data URLs, it reads only header dimensions without full
// pixel decoding and applies a 32x32 patch count clamped to [85, 10000].
// Remote URLs or unreadable headers fall back to imageTokenEstimate (1600).
func EstimateImageTokens(bl ContentBlock) int64 {
	if bl.URL == "" && bl.URI == "" {
		return 0
	}
	w, h, ok := decodeDataURLImageDimensions(bl.URL)
	if !ok || w <= 0 || h <= 0 {
		return imageTokenEstimate
	}
	patchesWide := (int64(w) + imagePatchSize - 1) / imagePatchSize
	patchesHigh := (int64(h) + imagePatchSize - 1) / imagePatchSize
	if patchesWide > maxImageTokenEstimate/max(patchesHigh, 1) {
		return maxImageTokenEstimate
	}
	patches := patchesWide * patchesHigh
	if patches < minImageTokenEstimate {
		return minImageTokenEstimate
	}
	if patches > maxImageTokenEstimate {
		return maxImageTokenEstimate
	}
	return patches
}

func decodeDataURLImageDimensions(rawURL string) (width, height int, ok bool) {
	if len(rawURL) < 12 || !strings.EqualFold(rawURL[:5], "data:") {
		return 0, 0, false
	}
	headerWindow := rawURL[:min(len(rawURL), 256)]
	comma := strings.IndexByte(headerWindow, ',')
	if comma < 0 {
		return 0, 0, false
	}
	meta := strings.ToLower(rawURL[5:comma])
	if !strings.Contains(meta, ";base64") {
		return 0, 0, false
	}
	payload := strings.TrimRight(rawURL[comma+1:], "= \t\r\n")
	if payload == "" {
		return 0, 0, false
	}
	decoder := base64.NewDecoder(base64.RawStdEncoding, strings.NewReader(payload))
	br := bufio.NewReaderSize(io.LimitReader(decoder, maxImageHeaderDecodeBytes), 512)
	if hdr, err := br.Peek(30); err == nil {
		if w, h, webpOK := parseWebPDimensions(hdr); webpOK {
			return w, h, true
		}
	}
	cfg, _, err := image.DecodeConfig(br)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

func parseWebPDimensions(hdr []byte) (width, height int, ok bool) {
	if len(hdr) < 30 || string(hdr[0:4]) != "RIFF" || string(hdr[8:12]) != "WEBP" {
		return 0, 0, false
	}
	switch string(hdr[12:16]) {
	case "VP8 ":
		if hdr[23] != 0x9d || hdr[24] != 0x01 || hdr[25] != 0x2a {
			return 0, 0, false
		}
		w := int(binary.LittleEndian.Uint16(hdr[26:28]) & 0x3fff)
		h := int(binary.LittleEndian.Uint16(hdr[28:30]) & 0x3fff)
		return w, h, w > 0 && h > 0
	case "VP8L":
		if hdr[20] != 0x2f {
			return 0, 0, false
		}
		bits := binary.LittleEndian.Uint32(hdr[21:25])
		w := int(bits&0x3fff) + 1
		h := int((bits>>14)&0x3fff) + 1
		return w, h, w > 0 && h > 0
	case "VP8X":
		w := (int(hdr[24]) | int(hdr[25])<<8 | int(hdr[26])<<16) + 1
		h := (int(hdr[27]) | int(hdr[28])<<8 | int(hdr[29])<<16) + 1
		return w, h, w > 0 && h > 0
	default:
		return 0, 0, false
	}
}

// EstimateMessageTokens estimates token count for a single message,
// including role overhead, model-visible text/thinking, images, and tool calls.
func EstimateMessageTokens(msg Message) int64 {
	msg = forModelAudience(msg)
	tokens := int64(4) // role + message framing overhead
	var textBytes int64
	addText := func(n int) {
		if n <= 0 {
			return
		}
		if textBytes > 0 {
			textBytes++ // '\n' separator between blocks
		}
		textBytes += int64(n)
	}
	if msg.Content != "" {
		textBytes = int64(len(msg.Content))
	}
	textBlocksMirrorContent := textBlockContent(msg.Blocks) == msg.Content
	for _, bl := range msg.Blocks {
		switch bl.Kind {
		case BlockKindText:
			if bl.Text == "" || textBlocksMirrorContent {
				continue
			}
			addText(len(bl.Text))
		case BlockKindThinking:
			if bl.Text == "" {
				continue
			}
			addText(len("<thinking>\n") + len(bl.Text) + len("\n</thinking>"))
		case BlockKindImage:
			tokens += EstimateImageTokens(bl)
		case BlockKindToolCall:
			if bl.Name == "" {
				continue
			}
			addText(len("→ tool_call(") + len(bl.Name) + len("): ") + len(bl.Arguments))
		default:
			if bl.Text != "" {
				addText(len(bl.Text))
			}
		}
	}
	tokens += estimateBytesTokens(textBytes)
	tokens += EstimateTokens(msg.Name)
	for _, tc := range msg.ToolCalls {
		tokens += EstimateTokens(tc.Name)
		tokens += EstimateTokens(tc.Arguments)
		tokens += 4 // per-tool-call overhead
	}
	return tokens
}

// EstimateMessagesTokens estimates total token count for a slice of messages.
func EstimateMessagesTokens(msgs []Message) int64 {
	total := int64(3) // conversation framing overhead
	for _, msg := range msgs {
		total += EstimateMessageTokens(msg)
	}
	return total
}

// EstimateToolDefinitionsTokens estimates token overhead of tool definitions
// in the request (they count against the context window).
func EstimateToolDefinitionsTokens(defs []ToolDefinition) int64 {
	if len(defs) == 0 {
		return 0
	}
	total := int64(0)
	for _, def := range defs {
		total += EstimateTokens(def.Name)
		total += EstimateTokens(def.Description)
		if def.Parameters != nil {
			if data, err := json.Marshal(def.Parameters); err == nil {
				total += EstimateTokens(string(data))
			}
		}
		total += 10 // per-tool overhead (type, function wrapper, etc.)
	}
	return total
}
