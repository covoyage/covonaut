package acp

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/covoyage/covonaut/agentcore"
)

func validURI(value string) bool {
	u, err := url.Parse(value)
	return err == nil && u.Scheme != "" && value != ""
}

func imageMIME(value string) bool {
	switch value {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

func textMIME(value string) bool {
	if value == "" {
		return true
	}
	m, _, err := mime.ParseMediaType(value)
	return err == nil && (strings.HasPrefix(m, "text/") || m == "application/json" ||
		m == "application/xml" || strings.HasSuffix(m, "+json") || strings.HasSuffix(m, "+xml"))
}

// inferResourceBlobMIME infers an omitted ACP resource blob MIME type from a
// data URI prefix, filename extension, or content signature.
func inferResourceBlobMIME(rawURI string, data []byte) string {
	if strings.HasPrefix(rawURI, "data:") {
		rest := strings.TrimPrefix(rawURI, "data:")
		if idx := strings.IndexByte(rest, ','); idx > 0 {
			header := strings.TrimSuffix(rest[:idx], ";base64")
			if header != "" {
				if m, _, err := mime.ParseMediaType(header); err == nil && m != "" {
					return m
				}
			}
		}
	}
	if u, err := url.Parse(rawURI); err == nil {
		if ext := strings.ToLower(path.Ext(u.Path)); ext != "" {
			if byExt := mime.TypeByExtension(ext); byExt != "" {
				if m, _, err := mime.ParseMediaType(byExt); err == nil && m != "" {
					return m
				}
			}
			switch ext {
			case ".md", ".markdown":
				return "text/markdown"
			case ".go", ".rs", ".ts", ".tsx", ".jsx", ".py", ".rb", ".sh", ".yaml", ".yml", ".toml", ".sql", ".ini", ".env", ".txt":
				return "text/plain"
			case ".json":
				return "application/json"
			case ".xml":
				return "application/xml"
			case ".png":
				return "image/png"
			case ".jpg", ".jpeg":
				return "image/jpeg"
			case ".gif":
				return "image/gif"
			case ".webp":
				return "image/webp"
			}
		}
	}
	if len(data) > 0 {
		detected := http.DetectContentType(data)
		if m, _, err := mime.ParseMediaType(detected); err == nil {
			if imageMIME(m) || (textMIME(m) && m != "") {
				return m
			}
		}
	}
	return ""
}

func parsePrompt(blocks []json.RawMessage, supports func(string) bool) (agentcore.Message, error) {
	message := agentcore.Message{ID: rand.Text(), Role: agentcore.RoleUser}
	original := make([]any, 0, len(blocks))
	for i, raw := range blocks {
		var b struct {
			Type        string  `json:"type"`
			Text        *string `json:"text"`
			Data        *string `json:"data"`
			URI         string  `json:"uri"`
			Name        string  `json:"name"`
			MIMEType    string  `json:"mimeType"`
			Annotations *struct {
				Audience []agentcore.Role `json:"audience"`
			} `json:"annotations"`
			Resource *struct {
				URI      string  `json:"uri"`
				MIMEType string  `json:"mimeType"`
				Text     *string `json:"text"`
				Blob     *string `json:"blob"`
			} `json:"resource"`
		}
		invalid := func(reason string) error { return fmt.Errorf("prompt block %d: %s", i, reason) }
		if err := json.Unmarshal(raw, &b); err != nil {
			return message, invalid(err.Error())
		}
		if b.Type != "text" && (supports == nil || !supports(b.Type)) {
			return message, invalid("unsupported content type " + b.Type)
		}
		var block agentcore.ContentBlock
		switch b.Type {
		case "text":
			if b.Text == nil {
				return message, invalid("text is required")
			}
			block = agentcore.ContentBlock{Kind: agentcore.BlockKindText, Text: *b.Text}
			if b.Annotations != nil {
				for _, role := range b.Annotations.Audience {
					if role != agentcore.RoleUser && role != agentcore.RoleAssistant {
						return message, invalid("annotation audience must be user or assistant")
					}
				}
				block.Audience = append([]agentcore.Role(nil), b.Annotations.Audience...)
			}
		case "image":
			if !imageMIME(b.MIMEType) {
				return message, invalid("unsupported image MIME type")
			}
			if b.Data != nil {
				data, err := base64.StdEncoding.DecodeString(*b.Data)
				if err != nil || len(data) == 0 {
					return message, invalid("image data must be nonempty base64")
				}
				block = agentcore.ContentBlock{Kind: agentcore.BlockKindImage, URL: "data:" + b.MIMEType + ";base64," + *b.Data, MediaType: b.MIMEType, URI: b.URI}
			} else if validURI(b.URI) && !strings.HasPrefix(b.URI, "data:") {
				block = agentcore.ContentBlock{Kind: agentcore.BlockKindResourceLink, URI: b.URI, Name: path.Base(b.URI), MediaType: b.MIMEType}
			} else {
				return message, invalid("image data or a reference URI is required")
			}
		case "resource_link":
			if !validURI(b.URI) || strings.HasPrefix(b.URI, "data:") {
				return message, invalid("resource link requires a reference URI")
			}
			block = agentcore.ContentBlock{Kind: agentcore.BlockKindResourceLink, URI: b.URI, Name: b.Name, MediaType: b.MIMEType}
		case "resource":
			r := b.Resource
			if r == nil || !validURI(r.URI) || (r.Text == nil) == (r.Blob == nil) {
				return message, invalid("resource requires URI and exactly one of text or blob")
			}
			block = agentcore.ContentBlock{Kind: agentcore.BlockKindResource, URI: r.URI, MediaType: r.MIMEType}
			if r.Text != nil {
				if !textMIME(r.MIMEType) {
					return message, invalid("unsupported textual resource MIME type")
				}
				block.Text = *r.Text
			} else {
				data, err := base64.StdEncoding.DecodeString(*r.Blob)
				if err != nil {
					return message, invalid("resource blob must be base64")
				}
				mediaType := r.MIMEType
				if mediaType == "" {
					mediaType = inferResourceBlobMIME(r.URI, data)
					block.MediaType = mediaType
				}
				if textMIME(mediaType) && mediaType != "" {
					if !utf8.Valid(data) {
						return message, invalid("text resource blob must contain UTF-8")
					}
					block.Text = string(data)
				} else if imageMIME(mediaType) && len(data) > 0 {
					block.Blob = *r.Blob
				} else {
					return message, invalid("unsupported binary resource MIME type")
				}
			}
		default:
			return message, invalid("unsupported content type " + b.Type)
		}
		message.Blocks = append(message.Blocks, block)
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return message, invalid(err.Error())
		}
		original = append(original, value)
	}
	message.Metadata = map[string]any{"acp.prompt": original}
	return message, nil
}

func promptText(message agentcore.Message) string {
	return agentcore.MessageCollapseForLLM(message, false).Content
}

func publishPrompt(sessionID string, message agentcore.Message, notify func(string, any)) bool {
	content, ok := message.Metadata["acp.prompt"].([]any)
	if !ok || len(content) == 0 {
		return false
	}
	for _, block := range content {
		notify("session/update", SessionNotification{SessionID: sessionID, Update: SessionUpdate{
			SessionUpdate: "user_message_chunk", MessageID: message.ID, Content: block,
		}})
	}
	return true
}

func publicUserMessage(message agentcore.Message) bool {
	if message.Name == "" {
		return true
	}
	content, ok := message.Metadata["acp.prompt"].([]any)
	return ok && len(content) > 0
}

func restorePromptAudiences(agent AgentInstance) error {
	messages := agent.Core().State().Messages()
	changed := false
	for i, message := range messages {
		if message.Role != agentcore.RoleUser {
			continue
		}
		content, ok := message.Metadata["acp.prompt"].([]any)
		if !ok {
			continue
		}
		annotated := false
		for _, value := range content {
			if block, ok := value.(map[string]any); ok && block["type"] == "text" && block["annotations"] != nil {
				annotated = true
			}
		}
		if !annotated {
			continue
		}
		blocks := make([]json.RawMessage, 0, len(content))
		for _, value := range content {
			raw, err := json.Marshal(value)
			if err != nil {
				return fmt.Errorf("encode stored ACP prompt: %w", err)
			}
			blocks = append(blocks, raw)
		}
		parsed, err := parsePrompt(blocks, func(string) bool { return true })
		if err != nil {
			return fmt.Errorf("restore stored ACP prompt audience: %w", err)
		}
		message.Content, message.Blocks = parsed.Content, parsed.Blocks
		messages[i] = message
		changed = true
	}
	if changed {
		agent.Core().State().ReplaceMessages(messages)
	}
	return nil
}
