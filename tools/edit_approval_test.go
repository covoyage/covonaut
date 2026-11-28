package tools

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestEditPlanningApprovalUsesOneReadAndNoWritesOnDenial(t *testing.T) {
	for _, allow := range []bool{true, false} {
		before := "\xef\xbb\xbfold\r\n"
		ops := &snapshotEditOps{content: []byte(before)}
		var core *agentcore.Agent
		cfg := agentcore.Config{}
		requests := 0
		cfg.GlobalBefore = []agentcore.BeforeHook{func(ctx context.Context, _ *agentcore.HookContext) error {
			return core.DeferToolMutationApprovalForContext(ctx, func(_ context.Context, raw json.RawMessage) error {
				requests++
				diffs, err := agentcore.DecodeFileDiffs(raw)
				if err != nil {
					t.Fatal(err)
				}
				if ops.reads != 1 || ops.writes != 0 || len(diffs) != 1 || diffs[0].OldText == nil || *diffs[0].OldText != before ||
					diffs[0].NewText != "\xef\xbb\xbfnew\r\n" {
					t.Fatal("approval did not reuse the exact read-only edit plan")
				}
				if !allow {
					return errors.New("denied")
				}
				return nil
			})
		}}
		core = agentcore.New(cfg)
		core.RegisterTools(NewEditTool(filepath.Join(t.TempDir(), "workspace"), &EditToolConfig{Operations: ops}))
		_, err := core.InvokeTool(t.Context(), "edit", json.RawMessage(`{"path":"file","edits":[{"oldText":"old","newText":"new"}]}`))
		core.Close()
		if requests != 1 || ops.reads != 1 || allow && (err != nil || ops.writes != 1) || !allow && (err == nil || ops.writes != 0 || string(ops.content) != before) {
			t.Fatalf("plan/approval contract: allow %v reads %d writes %d requests %d err %v", allow, ops.reads, ops.writes, requests, err)
		}
	}
}
