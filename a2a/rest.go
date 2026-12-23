package a2a

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// REST path prefix. The REST transport is mounted under /rest/.
const restPrefix = "/rest"

// ---------------------------------------------------------------------------
// REST handlers — HTTP+JSON transport binding (A2A 1.0)
//
// Unlike JSON-RPC, REST sends direct JSON request/response bodies without
// the JSON-RPC envelope. Streaming uses SSE with direct JSON events.
// ---------------------------------------------------------------------------

// handleRESTSendMessage handles POST /rest/message:send
func (s *Server) handleRESTSendMessage(w http.ResponseWriter, r *http.Request) {
	body, ok := readRESTBody(w, r, s.maxRequestBody)
	if !ok {
		return
	}
	var params v1SendMessageRequest
	if err := json.Unmarshal(body, &params); err != nil {
		writeRESTError(w, http.StatusBadRequest, "invalid request body: %v", err)
		return
	}
	ctx := r.Context()
	if handler, ok := s.handler.(V1MessageHandler); ok {
		result, err := handler.SendMessage(ctx, params)
		if err != nil {
			writeRESTError(w, http.StatusInternalServerError, "send message failed: %v", err)
			return
		}
		writeRESTJSON(w, result)
		return
	}
	// Fallback: convert to legacy SendTask.
	legacyReq, err := params.toLegacy()
	if err != nil {
		writeRESTError(w, http.StatusBadRequest, "invalid params: %v", err)
		return
	}
	task, err := s.handler.SendTask(ctx, legacyReq)
	if err != nil {
		writeRESTError(w, http.StatusInternalServerError, "send task failed: %v", err)
		return
	}
	s.recordTask(task)
	v1T := taskToV1(task)
	writeRESTJSON(w, &V1SendMessageResponse{Task: &v1T})
}

// handleRESTStreamMessage handles POST /rest/message:stream (SSE)
func (s *Server) handleRESTStreamMessage(w http.ResponseWriter, r *http.Request) {
	body, ok := readRESTBody(w, r, s.maxRequestBody)
	if !ok {
		return
	}
	var params v1SendMessageRequest
	if err := json.Unmarshal(body, &params); err != nil {
		writeRESTError(w, http.StatusBadRequest, "invalid request body: %v", err)
		return
	}
	ctx := r.Context()
	if handler, ok := s.handler.(V1StreamingMessageHandler); ok {
		stream, err := handler.SendStreamingMessage(ctx, params)
		if err != nil {
			writeRESTError(w, http.StatusInternalServerError, "streaming failed: %v", err)
			return
		}
		streamRESTSSE(ctx, w, stream)
		return
	}
	// Fallback: legacy SendTask with SSE streaming.
	legacyReq, err := params.toLegacy()
	if err != nil {
		writeRESTError(w, http.StatusBadRequest, "invalid params: %v", err)
		return
	}
	flusher, ok := prepareV1SSE(w)
	if !ok {
		writeRESTError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}
	updates := s.subscribeToTask(legacyReq.ID)
	defer s.unsubscribeFromTask(legacyReq.ID, updates)
	type taskResult struct {
		task *Task
		err  error
	}
	resultCh := make(chan taskResult, 1)
	go func() {
		task, err := s.handler.SendTask(ctx, legacyReq)
		resultCh <- taskResult{task: task, err: err}
	}()
	heartbeat := time.NewTicker(30 * time.Second)
	defer heartbeat.Stop()
	var initialTask *Task
	for initialTask == nil {
		select {
		case <-ctx.Done():
			return
		case result := <-resultCh:
			if result.err != nil {
				writeV1SSEError(w, flusher, nil, JSONRPCInternalError, result.err.Error())
				return
			}
			initialTask = result.task
		case <-heartbeat.C:
			fmt.Fprintf(w, ": heartbeat\n\n")
			flusher.Flush()
		}
	}
	s.recordTask(initialTask)
	data, _ := json.Marshal(map[string]any{"task": taskToV1(initialTask)})
	fmt.Fprintf(w, "data: %s\n\n", data)
	flusher.Flush()
	if isTerminalState(initialTask.State) || initialTask.State == TaskStateInputRequired {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-updates.done:
			return
		case event := <-updates.events:
			if !writeV1SSEEvent(w, flusher, nil, streamResponseFromLegacy(legacyReq.ID, legacyReq.SessionID, event)) {
				return
			}
			if event.Final {
				return
			}
		case <-heartbeat.C:
			fmt.Fprintf(w, ": heartbeat\n\n")
			flusher.Flush()
		}
	}
}

// handleRESTGetTask handles GET /rest/tasks/{id}
func (s *Server) handleRESTGetTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeRESTError(w, http.StatusBadRequest, "missing task id")
		return
	}
	var historyLength *int
	if raw := r.URL.Query().Get("historyLength"); raw != "" {
		val, err := strconv.Atoi(raw)
		if err != nil || val < 0 {
			writeRESTError(w, http.StatusBadRequest, "invalid historyLength: %v", raw)
			return
		}
		historyLength = &val
	}
	task, err := s.handler.GetTask(r.Context(), GetTaskRequest{ID: id, HistoryLength: deint(historyLength)})
	if err != nil {
		writeRESTError(w, http.StatusNotFound, "task not found: %v", err)
		return
	}
	s.recordTask(task)
	response := task
	if historyLength != nil && len(response.History) > *historyLength {
		trimmed := cloneTask(response)
		trimmed.History = trimmed.History[len(trimmed.History)-*historyLength:]
		response = trimmed
	}
	writeRESTJSON(w, taskToV1(response))
}

// handleRESTTaskAction handles POST /rest/tasks/{idAndAction}
// Actions: :cancel, :subscribe
func (s *Server) handleRESTTaskAction(w http.ResponseWriter, r *http.Request) {
	idAndAction := r.PathValue("idAndAction")
	if idAndAction == "" {
		writeRESTError(w, http.StatusBadRequest, "missing task id and action")
		return
	}
	ctx := r.Context()

	if id, ok := strings.CutSuffix(idAndAction, ":cancel"); ok {
		task, err := s.handler.CancelTask(ctx, CancelTaskRequest{ID: id})
		if err != nil {
			writeRESTError(w, http.StatusBadRequest, "cancel failed: %v", err)
			return
		}
		s.recordTask(task)
		writeRESTJSON(w, taskToV1(task))
		return
	}

	if id, ok := strings.CutSuffix(idAndAction, ":subscribe"); ok {
		if !s.handler.Card().Capabilities.Streaming {
			writeRESTError(w, http.StatusBadRequest, "streaming not supported")
			return
		}
		resub, ok := s.handler.(interface {
			ResubscribeTask(ctx context.Context, taskID string) (*TaskStream, error)
		})
		if !ok {
			writeRESTError(w, http.StatusNotImplemented, "task resubscription is not supported by this handler")
			return
		}
		ts, err := resub.ResubscribeTask(ctx, id)
		if err != nil {
			writeRESTError(w, http.StatusInternalServerError, "subscribe failed: %v", err)
			return
		}
		flusher, ok := prepareV1SSE(w)
		if !ok {
			writeRESTError(w, http.StatusInternalServerError, "streaming not supported")
			return
		}
		streamLegacySSE(ctx, w, flusher, ts)
		return
	}

	writeRESTError(w, http.StatusBadRequest, "unknown action in path: %s", idAndAction)
}

// handleRESTCreatePushConfig handles POST /rest/tasks/{id}/pushNotificationConfigs
func (s *Server) handleRESTCreatePushConfig(w http.ResponseWriter, r *http.Request) {
	if !s.handler.Card().Capabilities.PushNotifications {
		writeRESTError(w, http.StatusBadRequest, "push notifications not supported")
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeRESTError(w, http.StatusBadRequest, "missing task id")
		return
	}
	body, ok := readRESTBody(w, r, s.maxRequestBody)
	if !ok {
		return
	}
	var config V1TaskPushNotificationConfig
	if err := json.Unmarshal(body, &config); err != nil {
		writeRESTError(w, http.StatusBadRequest, "invalid request body: %v", err)
		return
	}
	if config.URL == "" {
		writeRESTError(w, http.StatusBadRequest, "url is required")
		return
	}
	if !s.allowPrivateV1Push {
		if err := validateWebhookURL(config.URL); err != nil {
			writeRESTError(w, http.StatusBadRequest, "invalid webhook URL: %v", err)
			return
		}
	}
	config.TaskID = id
	if config.ID == "" {
		config.ID = fmt.Sprintf("push-%d", time.Now().UnixNano())
	}
	if err := s.handler.SetPushNotification(r.Context(), SetPushNotificationRequest{
		ID:     id,
		Config: PushNotificationConfig{URL: config.URL, Token: config.Token},
	}); err != nil {
		writeRESTError(w, http.StatusInternalServerError, "failed to set push config: %v", err)
		return
	}
	s.storeV1PushConfig(config)
	writeRESTJSON(w, config)
}

// handleRESTGetPushConfig handles GET /rest/tasks/{id}/pushNotificationConfigs/{configId}
func (s *Server) handleRESTGetPushConfig(w http.ResponseWriter, r *http.Request) {
	if !s.handler.Card().Capabilities.PushNotifications {
		writeRESTError(w, http.StatusBadRequest, "push notifications not supported")
		return
	}
	taskID := r.PathValue("id")
	configID := r.PathValue("configId")
	if taskID == "" || configID == "" {
		writeRESTError(w, http.StatusBadRequest, "missing task id or config id")
		return
	}
	s.v1PushMu.RLock()
	config, ok := s.v1PushConfigs[taskID][configID]
	s.v1PushMu.RUnlock()
	if !ok {
		writeRESTError(w, http.StatusNotFound, "push notification config not found")
		return
	}
	writeRESTJSON(w, config)
}

// handleRESTListPushConfigs handles GET /rest/tasks/{id}/pushNotificationConfigs
func (s *Server) handleRESTListPushConfigs(w http.ResponseWriter, r *http.Request) {
	if !s.handler.Card().Capabilities.PushNotifications {
		writeRESTError(w, http.StatusBadRequest, "push notifications not supported")
		return
	}
	taskID := r.PathValue("id")
	if taskID == "" {
		writeRESTError(w, http.StatusBadRequest, "missing task id")
		return
	}
	query := r.URL.Query()
	pageSize := 50
	if raw := query.Get("pageSize"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			writeRESTError(w, http.StatusBadRequest, "pageSize must be between 1 and 100")
			return
		}
		pageSize = n
	}
	pageToken := query.Get("pageToken")

	s.v1PushMu.RLock()
	byID := s.v1PushConfigs[taskID]
	configs := make([]V1TaskPushNotificationConfig, 0, len(byID))
	for _, cfg := range byID {
		configs = append(configs, cfg)
	}
	s.v1PushMu.RUnlock()
	sort.Slice(configs, func(i, j int) bool { return configs[i].ID < configs[j].ID })

	start := 0
	if pageToken != "" {
		for i, cfg := range configs {
			if cfg.ID > pageToken {
				start = i
				break
			}
			start = len(configs)
		}
	}
	end := start + pageSize
	if end > len(configs) {
		end = len(configs)
	}
	nextToken := ""
	if end < len(configs) && end > start {
		nextToken = configs[end-1].ID
	}
	writeRESTJSON(w, V1ListPushConfigsResponse{
		Configs:       configs[start:end],
		NextPageToken: nextToken,
	})
}

// handleRESTDeletePushConfig handles DELETE /rest/tasks/{id}/pushNotificationConfigs/{configId}
func (s *Server) handleRESTDeletePushConfig(w http.ResponseWriter, r *http.Request) {
	if !s.handler.Card().Capabilities.PushNotifications {
		writeRESTError(w, http.StatusBadRequest, "push notifications not supported")
		return
	}
	taskID := r.PathValue("id")
	configID := r.PathValue("configId")
	if taskID == "" || configID == "" {
		writeRESTError(w, http.StatusBadRequest, "missing task id or config id")
		return
	}
	s.v1PushMu.Lock()
	configs := s.v1PushConfigs[taskID]
	if configs == nil {
		s.v1PushMu.Unlock()
		writeRESTError(w, http.StatusNotFound, "push notification config not found")
		return
	}
	if _, exists := configs[configID]; !exists {
		s.v1PushMu.Unlock()
		writeRESTError(w, http.StatusNotFound, "push notification config not found")
		return
	}
	delete(configs, configID)
	remaining := len(configs)
	if remaining == 0 {
		delete(s.v1PushConfigs, taskID)
	}
	s.v1PushMu.Unlock()
	if remaining == 0 {
		if deleter, ok := s.handler.(PushNotificationDeleter); ok {
			_ = deleter.DeletePushNotification(r.Context(), taskID)
		}
	}
	writeRESTJSON(w, map[string]any{})
}

// handleRESTGetExtendedAgentCard handles GET /rest/extendedAgentCard
func (s *Server) handleRESTGetExtendedAgentCard(w http.ResponseWriter, _ *http.Request) {
	if s.extendedCard == nil {
		writeRESTError(w, http.StatusNotFound, "extended Agent Card not configured")
		return
	}
	if s.auth.APIKey == "" && s.auth.BearerToken == "" {
		writeRESTError(w, http.StatusForbidden, "extended Agent Card requires an authentication mechanism")
		return
	}
	writeRESTJSON(w, s.effectiveExtendedAgentCard())
}

// handleRESTListTasks handles GET /rest/tasks
func (s *Server) handleRESTListTasks(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	contextID := query.Get("contextId")
	if contextID == "" {
		contextID = query.Get("sessionId")
	}
	legacyState, err := taskStateFromV1(query.Get("status"))
	if err != nil {
		writeRESTError(w, http.StatusBadRequest, "%v", err)
		return
	}
	var historyLength *int
	if raw := query.Get("historyLength"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeRESTError(w, http.StatusBadRequest, "historyLength must be non-negative")
			return
		}
		historyLength = &n
	}
	pageSize := 50
	if raw := query.Get("pageSize"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			writeRESTError(w, http.StatusBadRequest, "pageSize must be between 1 and 100")
			return
		}
		pageSize = n
	} else if raw := query.Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 1 && n <= 100 {
			pageSize = n
		}
	}
	var statusAfter time.Time
	if raw := query.Get("statusTimestampAfter"); raw != "" {
		statusAfter, err = time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			writeRESTError(w, http.StatusBadRequest, "statusTimestampAfter must be an RFC3339 timestamp")
			return
		}
	}
	cursor, err := decodeV1TaskCursor(query.Get("pageToken"))
	if err != nil {
		writeRESTError(w, http.StatusBadRequest, "%v", err)
		return
	}
	includeArtifacts := query.Get("includeArtifacts") == "true"

	result, err := s.handler.QueryTasks(r.Context(), QueryTasksRequest{
		SessionID: contextID,
		State:     legacyState,
	})
	if err != nil {
		writeRESTError(w, http.StatusInternalServerError, "query failed: %v", err)
		return
	}
	sort.SliceStable(result.Tasks, func(i, j int) bool {
		left, right := taskUpdatedAt(result.Tasks[i]), taskUpdatedAt(result.Tasks[j])
		if left.Equal(right) {
			return result.Tasks[i].ID < result.Tasks[j].ID
		}
		return left.After(right)
	})
	matching := make([]*Task, 0, len(result.Tasks))
	for _, task := range result.Tasks {
		updatedAt := taskUpdatedAt(task)
		if !statusAfter.IsZero() && updatedAt.Before(statusAfter) {
			continue
		}
		matching = append(matching, task)
	}
	filtered := make([]*Task, 0, len(matching))
	for _, task := range matching {
		if cursor != nil && !taskAfterV1Cursor(task, *cursor) {
			continue
		}
		filtered = append(filtered, task)
	}
	total := len(matching)
	end := pageSize
	if end > len(filtered) {
		end = len(filtered)
	}
	tasks := make([]V1Task, 0, end)
	for _, t := range filtered[:end] {
		tasks = append(tasks, taskToV1Options(t, historyLength, includeArtifacts))
	}
	nextPageToken := ""
	if end < len(filtered) && end > 0 {
		nextPageToken = encodeV1TaskCursor(filtered[end-1])
	}
	writeRESTJSON(w, V1ListTasksResponse{
		Tasks:         tasks,
		NextPageToken: nextPageToken,
		PageSize:      pageSize,
		TotalSize:     total,
	})
}

// ---------------------------------------------------------------------------
// REST helpers
// ---------------------------------------------------------------------------

func readRESTBody(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, bool) {
	if maxBytes <= 0 {
		maxBytes = defaultMaxRequestBody
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeRESTError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return nil, false
		}
		writeRESTError(w, http.StatusBadRequest, "failed to read body: %v", err)
		return nil, false
	}
	if len(body) == 0 {
		writeRESTError(w, http.StatusBadRequest, "empty request body")
		return nil, false
	}
	return body, true
}

func writeRESTJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeRESTError(w http.ResponseWriter, status int, format string, args ...any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"code":    status,
			"message": fmt.Sprintf(format, args...),
		},
	})
}

// streamRESTSSE streams V1StreamResponse events as SSE for REST transport.
func streamRESTSSE(ctx context.Context, w http.ResponseWriter, stream <-chan V1StreamResponse) {
	flusher, ok := prepareV1SSE(w)
	if !ok {
		writeRESTError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}
	first := true
	taskStream := false
	for {
		select {
		case <-ctx.Done():
			return
		case event, open := <-stream:
			if !open {
				if first {
					writeV1SSEError(w, flusher, nil, A2AErrorInvalidAgentResponse, "stream closed before its initial task or message")
				}
				return
			}
			if err := validateNativeV1StreamEvent(event, first, taskStream); err != nil {
				writeV1SSEError(w, flusher, nil, A2AErrorInvalidAgentResponse, err.Error())
				return
			}
			if first {
				taskStream = event.Task != nil
				first = false
			}
			if !writeV1SSEEvent(w, flusher, nil, &event) {
				return
			}
			if event.Message != nil {
				return
			}
			if event.StatusUpdate != nil && isTerminalOrInterruptedV1State(event.StatusUpdate.Status.State) {
				return
			}
		}
	}
}

// streamLegacySSE streams legacy TaskStream events as SSE for REST transport.
func streamLegacySSE(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, ts *TaskStream) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		ev, ok := ts.Recv()
		if !ok {
			return
		}
		if ev != nil && ev.Result != nil {
			v1Task := taskToV1(ev.Result)
			data, _ := json.Marshal(V1StreamResponse{Task: &v1Task})
			fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		}
		if ev != nil && ev.Final {
			return
		}
	}
}

func deint(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
