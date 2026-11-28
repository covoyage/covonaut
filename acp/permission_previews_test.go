package acp

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestPermissionPreviewUsesStandardNullEmptyAndCompleteDiffs(t *testing.T) {
	content, err := permissionDiffContent(json.RawMessage(`[{"path":"/new","oldText":null,"newText":""},{"path":"/deleted","oldText":"","newText":""}]`))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(RequestPermissionParams{SessionID: "session", ToolCall: PermissionToolCall{ToolCallID: "call", Status: "pending", Content: content}, Options: DefaultPermissionOptions()})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"type":"diff","path":"/new","oldText":null,"newText":""`)) ||
		!bytes.Contains(raw, []byte(`"type":"diff","path":"/deleted","oldText":"","newText":""`)) {
		t.Fatalf("permission preview is not standard diff content: %s", raw)
	}
	for _, invalid := range []string{`[{"path":"relative","oldText":null,"newText":"new"}]`, `[{"path":"/file","newText":"new"}]`,
		`[{"path":"/valid","oldText":null,"newText":"new"},{"path":"relative","oldText":null,"newText":""}]`} {
		if content, err := permissionDiffContent(json.RawMessage(invalid)); err == nil || len(content) != 0 {
			t.Fatal("invalid preview was partially published")
		}
	}
}
