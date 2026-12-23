package acp

import (
	"context"
	"encoding/json"
	"fmt"
)

func (s *Server) buildConfigOptions(state *sessionState) []SessionConfigOption {
	models := s.buildModelState(state)
	modes := s.buildSessionModeState(state)
	model := SessionConfigOption{ID: "model", Name: "Model", Category: "model", Type: "select", CurrentValue: models.CurrentModelID}
	for _, value := range models.AvailableModels {
		model.Options = append(model.Options, SessionConfigValue{Value: value.ModelID, Name: value.Name, Description: value.Description})
	}
	mode := SessionConfigOption{ID: "mode", Name: "Mode", Category: "mode", Type: "select", CurrentValue: modes.CurrentModeID}
	for _, value := range modes.AvailableModes {
		mode.Options = append(mode.Options, SessionConfigValue{Value: value.ID, Name: value.Name, Description: value.Description})
	}
	if len(mode.Options) == 0 {
		mode.Options = []SessionConfigValue{{Value: state.Mode, Name: state.Mode}}
	}
	result := []SessionConfigOption{model, mode}
	if thinker, ok := state.Agent.(ThinkingAgent); ok {
		efforts := thinker.AvailableEfforts()
		if len(efforts) > 0 {
			option := SessionConfigOption{ID: "effort", Name: "Thought level", Category: "thought_level", Type: "select", CurrentValue: thinker.Effort()}
			for _, effort := range efforts {
				option.Options = append(option.Options, SessionConfigValue{Value: effort, Name: effort})
			}
			result = append(result, option)
		}
	}
	return result
}

func (s *Server) handleSetConfigOption(ctx context.Context, req *JSONRPCRequest) {
	var params SetSessionConfigParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		s.writeError(req.ID, -32602, "Invalid params", err.Error())
		return
	}
	state := s.sessionMgr.GetSession(params.SessionID)
	if state == nil {
		s.writeError(req.ID, -32002, "Session not found", params.SessionID)
		return
	}
	var value string
	if err := json.Unmarshal(params.Value, &value); err != nil || value == "" {
		s.writeError(req.ID, -32602, "Invalid config value", "select options require a non-empty string")
		return
	}
	allowed := false
	for _, option := range s.buildConfigOptions(state) {
		if option.ID != params.ConfigID {
			continue
		}
		for _, candidate := range option.Options {
			allowed = allowed || candidate.Value == value
		}
	}
	if !allowed {
		s.writeError(req.ID, -32602, "Invalid config option", "unknown option or value not advertised")
		return
	}
	if err := s.applySelection(ctx, state, params.ConfigID, value); err != nil {
		s.writeError(req.ID, -32003, "Update config failed", err.Error())
		return
	}
	s.publishConfig(state)
	s.publishContextUsage(ctx, state)
	s.writeResponse(req.ID, map[string]any{"configOptions": s.buildConfigOptions(state)})
}

func (s *Server) applySelection(ctx context.Context, state *sessionState, kind, value string) error {
	if state.IsRunning() {
		return fmt.Errorf("session is running; stop the active prompt before switching")
	}
	model, mode := state.Model, state.Mode
	switch kind {
	case "model":
		model = value
	case "mode":
		mode = value
	case "effort":
		thinker, ok := state.Agent.(ThinkingAgent)
		if !ok {
			return fmt.Errorf("agent does not support thought level")
		}
		allowed := false
		for _, effort := range thinker.AvailableEfforts() {
			allowed = allowed || effort == value
		}
		if !allowed {
			return fmt.Errorf("thought level is not advertised")
		}
		if err := thinker.SetEffortContext(ctx, value); err != nil {
			return err
		}
		state.Effort = thinker.Effort()
		options, err := optionsWithEffort(state.options, state.Effort)
		if err != nil {
			return err
		}
		state.options = options
		return s.sessionMgr.saveSessionMeta(state)
	default:
		return fmt.Errorf("unknown config option %q", kind)
	}
	if model == state.Model && mode == state.Mode {
		return ctx.Err()
	}
	if !supportsRuntimeRebuild(state.Agent) {
		return fmt.Errorf("agent does not support runtime configuration changes")
	}
	if err := rebuildSessionAgent(ctx, state.Agent, mode, model); err != nil {
		return err
	}
	prevModel, prevMode, prevEffort := state.Model, state.Mode, state.Effort
	state.Model, state.Mode = state.Agent.Model(), state.Agent.Mode()
	if thinker, ok := state.Agent.(ThinkingAgent); ok {
		effort := thinker.Effort()
		valid := effort == ""
		for _, candidate := range thinker.AvailableEfforts() {
			valid = valid || candidate == effort
		}
		if !valid {
			if err := thinker.SetEffortContext(ctx, ""); err != nil {
				state.Model, state.Mode, state.Effort = prevModel, prevMode, prevEffort
				return fmt.Errorf("clear invalid thought level after model change: %w", err)
			}
		}
		state.Effort = thinker.Effort()
	}
	var options map[string]json.RawMessage
	if len(state.options) > 0 {
		if err := json.Unmarshal(state.options, &options); err != nil {
			return err
		}
		delete(options, "effort")
		state.options, _ = json.Marshal(options)
	}
	updated, err := optionsWithEffort(state.options, state.Effort)
	if err != nil {
		return err
	}
	state.options = updated
	return s.sessionMgr.saveSessionMeta(state)
}

func (s *Server) publishConfig(state *sessionState) {
	s.publishCommands(state)
	s.sendNotification(state.SessionID, "session/update", map[string]any{
		"sessionId": state.SessionID, "update": map[string]any{
			"sessionUpdate": "config_option_update", "configOptions": s.buildConfigOptions(state),
		},
	})
	s.sendNotification(state.SessionID, "session/update", SessionNotification{
		SessionID: state.SessionID, Update: SessionUpdate{SessionUpdate: "current_mode_update", CurrentModeID: state.Mode},
	})
}
