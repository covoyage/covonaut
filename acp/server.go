package acp

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

type Server struct {
	sessionMgr *SessionManager
	agentInfo  AgentInfo
	authProv   AuthProvider
	logger     *slog.Logger
	reader     *bufio.Reader
	rawReader  io.Reader // underlying reader for read deadline support
	writer     io.Writer
	writerMu   sync.Mutex

	// Outbound client requests (e.g. session/request_permission) keyed by id.
	nextOutID atomic.Int64
	pending   map[string]chan acpResponse
	pendingMu sync.Mutex

	// Capabilities advertised by the client in initialize (fs, terminal).
	clientCaps    *ClientCapabilities
	clientCapsMu  sync.RWMutex
	prompts       sync.WaitGroup
	urlMu         sync.Mutex
	urlFlows      map[string]urlFlow
	nextURLID     atomic.Uint64
	urlClosed     bool
	unpromptedMu  sync.Mutex
	unprompted    map[string]struct{}
	authMu        sync.RWMutex
	authRequired  bool
	authenticated bool
}

// acpResponse carries a routed client response to a waiting outbound request.
type acpResponse struct {
	result json.RawMessage
	err    error
}

type ServerConfig struct {
	SessionManager *SessionManager
	AgentInfo      AgentInfo
	AuthProvider   AuthProvider
	Logger         *slog.Logger
	Reader         io.Reader
	Writer         io.Writer
}

func NewServer(cfg ServerConfig) *Server {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}

	if cfg.Reader == nil {
		cfg.Reader = os.Stdin
	}
	if cfg.Writer == nil {
		cfg.Writer = os.Stdout
	}
	if cfg.AuthProvider == nil {
		cfg.AuthProvider = &noopAuthProvider{}
	}
	authRequired := len(cfg.AuthProvider.AuthMethods()) > 0

	return &Server{
		authRequired: authRequired,
		sessionMgr:   cfg.SessionManager,
		agentInfo:    cfg.AgentInfo,
		authProv:     cfg.AuthProvider,
		logger:       cfg.Logger,
		reader:       bufio.NewReader(cfg.Reader),
		rawReader:    cfg.Reader,
		writer:       cfg.Writer,
		pending:      make(map[string]chan acpResponse),
	}
}

func (s *Server) SupportsSessionOptions() bool          { return true }
func (s *Server) SupportsStandardACP() bool             { return true }
func (s *Server) SupportsFullStandardACP() bool         { return true }
func (s *Server) SupportsPlannedMutationApproval() bool { return true }
func (s *Server) SupportsURLElicitation() bool          { return true }

// isTimeoutError returns true when an I/O error is due to a read deadline expiry.
func isTimeoutError(err error) bool {
	if e, ok := err.(interface{ Timeout() bool }); ok {
		return e.Timeout()
	}
	return false
}

func (s *Server) Run(ctx context.Context) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	defer s.clearURLs("", true)
	s.logger.Info("ACP server starting on stdio")
	if s.sessionMgr != nil {
		defer func() {
			stop()
			s.prompts.Wait()
			s.sessionMgr.Cleanup()
		}()
	}

	type readResult struct {
		line []byte
		err  error
	}
	const maxACPMessageBytes = 16 << 20
	readBoundedLine := func() ([]byte, error) {
		var line []byte
		for {
			frag, err := s.reader.ReadSlice('\n')
			if len(line)+len(frag) > maxACPMessageBytes {
				return nil, fmt.Errorf("message exceeds maximum size of %d bytes", maxACPMessageBytes)
			}
			line = append(line, frag...)
			if err == nil {
				return line, nil
			}
			if err == bufio.ErrBufferFull {
				continue
			}
			if err == io.EOF && len(line) > 0 {
				return line, nil
			}
			return line, err
		}
	}
	reads := make(chan readResult, 1)
	go func() {
		for {
			line, err := readBoundedLine()
			select {
			case reads <- readResult{line: line, err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil && !isTimeoutError(err) {
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			if closer, ok := s.rawReader.(io.Closer); ok {
				_ = closer.Close()
			}
			return nil
		case result := <-reads:
			if result.err != nil {
				if result.err == io.EOF {
					return nil
				}
				if isTimeoutError(result.err) {
					continue
				}
				return fmt.Errorf("read stdin: %w", result.err)
			}

			var req JSONRPCRequest
			if err := json.Unmarshal(result.line, &req); err != nil {
				s.writeError(nil, -32700, "Parse error", err.Error())
				continue
			}

			if req.JSONRPC != "2.0" {
				s.writeError(req.ID, -32600, "Invalid Request", "jsonrpc must be 2.0")
				continue
			}

			// A message with an id but no method is a response to one of our
			// outbound client requests (e.g. session/request_permission). Route it
			// to the waiting caller instead of treating it as a request.
			if req.Method == "" && req.ID != nil {
				s.deliverClientResponse(req.ID, result.line)
				continue
			}

			s.handleRequest(ctx, &req)
		}
	}
}

// sendRequest issues an outbound JSON-RPC request to the client and waits for
// the response. Used for client-side methods like session/request_permission.
func (s *Server) sendRequest(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	return s.sendRequestContext(context.Background(), method, params, timeout)
}

func (s *Server) sendRequestContext(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	idStr := fmt.Sprintf("acp-out-%d", s.nextOutID.Add(1))
	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("encode client request %s: %w", method, err)
	}
	reqBytes, err := json.Marshal(JSONRPCRequest{JSONRPC: "2.0", ID: idStr, Method: method, Params: paramsBytes})
	if err != nil {
		return nil, err
	}

	ch := make(chan acpResponse, 1)
	s.pendingMu.Lock()
	s.pending[idStr] = ch
	s.pendingMu.Unlock()
	defer func() {
		s.pendingMu.Lock()
		delete(s.pending, idStr)
		s.pendingMu.Unlock()
	}()

	s.writerMu.Lock()
	_, werr := fmt.Fprintf(s.writer, "%s\n", reqBytes)
	s.writerMu.Unlock()
	if werr != nil {
		return nil, werr
	}

	var deadline <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		deadline = timer.C
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-deadline:
		return nil, fmt.Errorf("client request %s timed out", method)
	case r := <-ch:
		return r.result, r.err
	}
}

// deliverClientResponse routes a client response to the waiting sendRequest.
func (s *Server) deliverClientResponse(id any, line []byte) {
	idStr, ok := id.(string)
	if !ok {
		return
	}
	s.pendingMu.Lock()
	ch := s.pending[idStr]
	delete(s.pending, idStr)
	s.pendingMu.Unlock()
	if ch == nil {
		return
	}
	var resp JSONRPCResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		ch <- acpResponse{err: err}
		return
	}
	if resp.Error != nil {
		ch <- acpResponse{err: resp.Error}
		return
	}
	ch <- acpResponse{result: resp.Result}
}

// RequestPermission asks the client (editor) to authorize a tool call and
// returns the user's outcome. Mirrors ACP's session/request_permission.
func (s *Server) RequestPermission(sessionID string, tc PermissionToolCall, options []PermissionOption) (*PermissionOutcome, error) {
	return s.requestPermissionContext(context.Background(), sessionID, tc, options)
}

func (s *Server) requestPermissionContext(ctx context.Context, sessionID string, tc PermissionToolCall, options []PermissionOption) (*PermissionOutcome, error) {
	raw, err := s.sendRequestContext(ctx, "session/request_permission", RequestPermissionParams{
		SessionID: sessionID,
		ToolCall:  tc,
		Options:   options,
	}, 5*time.Minute)
	if err != nil {
		return nil, err
	}
	var res RequestPermissionResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	return &res.Outcome, nil
}

// DefaultPermissionOptions are the standard allow/reject choices presented to
// the user for a tool-call permission request.
func DefaultPermissionOptions() []PermissionOption {
	return []PermissionOption{
		{OptionID: "allow_once", Name: "Allow", Kind: "allow_once"},
		{OptionID: "reject_once", Name: "Reject", Kind: "reject_once"},
	}
}

// clientSupportsFS reports whether the client advertised filesystem capability,
// meaning the agent should read/write through the editor (seeing unsaved
// buffers) instead of touching disk directly.
func (s *Server) clientSupportsFS() bool {
	s.clientCapsMu.RLock()
	defer s.clientCapsMu.RUnlock()
	return s.clientCaps != nil && s.clientCaps.FS != nil &&
		(s.clientCaps.FS.ReadTextFile || s.clientCaps.FS.WriteTextFile)
}

// ReadTextFile reads a file through the client (editor), seeing unsaved buffers.
func (s *Server) ReadTextFile(sessionID, path string) ([]byte, error) {
	return s.readTextFile(context.Background(), sessionID, path)
}

func (s *Server) readTextFile(ctx context.Context, sessionID, path string) ([]byte, error) {
	s.clientCapsMu.RLock()
	supported := s.clientCaps != nil && s.clientCaps.FS != nil && s.clientCaps.FS.ReadTextFile
	s.clientCapsMu.RUnlock()
	if !supported {
		return nil, fmt.Errorf("client does not support fs/read_text_file")
	}
	raw, err := s.sendRequestContext(ctx, "fs/read_text_file", map[string]any{
		"sessionId": sessionID,
		"path":      path,
	}, 30*time.Second)
	if err != nil {
		return nil, err
	}
	var res struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	return []byte(res.Content), nil
}

// WriteTextFile writes a file through the client (editor).
func (s *Server) WriteTextFile(sessionID, path string, content []byte) error {
	return s.writeTextFile(context.Background(), sessionID, path, content)
}

func (s *Server) writeTextFile(ctx context.Context, sessionID, path string, content []byte) error {
	s.clientCapsMu.RLock()
	supported := s.clientCaps != nil && s.clientCaps.FS != nil && s.clientCaps.FS.WriteTextFile
	s.clientCapsMu.RUnlock()
	if !supported {
		return fmt.Errorf("client does not support fs/write_text_file")
	}
	_, err := s.sendRequestContext(ctx, "fs/write_text_file", map[string]any{
		"sessionId": sessionID,
		"path":      path,
		"content":   string(content),
	}, 30*time.Second)
	return err
}

// sessionFS adapts the server's fs methods to the per-session ACPFileSystem.
type sessionFS struct {
	server    *Server
	sessionID string
	ctx       context.Context
}

func (f *sessionFS) ReadTextFile(path string) ([]byte, error) {
	return f.server.readTextFile(f.ctx, f.sessionID, path)
}

func (f *sessionFS) WriteTextFile(path string, content []byte) error {
	return f.server.writeTextFile(f.ctx, f.sessionID, path, content)
}

func (s *Server) writeResponse(id any, result any) {
	resp := JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
	}

	resultBytes, err := json.Marshal(result)
	if err != nil {
		s.writeError(id, -32603, "Internal error", err.Error())
		return
	}
	resp.Result = resultBytes

	data, _ := json.Marshal(resp)
	s.writerMu.Lock()
	fmt.Fprintf(s.writer, "%s\n", data)
	s.writerMu.Unlock()
}

func (s *Server) writeNotification(method string, params any) {
	_ = s.writeNotificationChecked(method, params)
}

func (s *Server) writeNotificationChecked(method string, params any) error {
	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return err
	}
	notif := JSONRPCNotification{
		JSONRPC: "2.0",
		Method:  method,
		Params:  paramsBytes,
	}
	data, err := json.Marshal(notif)
	if err != nil {
		return err
	}
	s.writerMu.Lock()
	defer s.writerMu.Unlock()
	_, err = fmt.Fprintf(s.writer, "%s\n", data)
	return err
}

func (s *Server) writeError(id any, code int, message string, data any) {
	resp := JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &JSONRPCError{
			Code:    code,
			Message: message,
			Data:    data,
		},
	}
	respData, _ := json.Marshal(resp)
	s.writerMu.Lock()
	fmt.Fprintf(s.writer, "%s\n", respData)
	s.writerMu.Unlock()
}

func (s *Server) handleRequest(ctx context.Context, req *JSONRPCRequest) {
	if req.ID == nil {
		if req.Method == "session/cancel" {
			s.handleCancel(req)
		} else {
			s.logger.Debug("ignored ACP notification", "method", req.Method)
		}
		return
	}
	defer func() {
		if r := recover(); r != nil {
			err := fmt.Errorf("panic in ACP handler: %v", r)
			s.logger.Error("ACP handler panic", "err", err)
			s.writeError(req.ID, -32603, "Internal error", err.Error())
		}
	}()
	if s.authRequired && req.Method != "initialize" && req.Method != "authenticate" {
		s.authMu.RLock()
		ok := s.authenticated
		s.authMu.RUnlock()
		if !ok {
			s.writeError(req.ID, -32000, "Authentication required", "authenticate before calling session methods")
			return
		}
	}
	switch req.Method {
	case "initialize":
		s.handleInitialize(req)
	case "authenticate":
		s.handleAuthenticateContext(ctx, req)
	case "session/new":
		s.handleNewSessionContext(ctx, req)
	case "session/load":
		s.handleLoadSessionContext(ctx, req)
	case "session/resume":
		s.handleResumeSessionContext(ctx, req)
	case "session/fork":
		s.handleForkSessionContext(ctx, req)
	case "session/close", "session/delete":
		s.handleSessionRelease(ctx, req)
	case "session/list":
		s.handleListSessionsContext(ctx, req)
	case "session/prompt":
		s.handlePrompt(ctx, req)
	case "session/cancel":
		s.handleCancel(req)
	case "session/set_mode":
		s.handleSetMode(ctx, req)
	case "session/set_model":
		s.handleSetModel(ctx, req)
	case "session/set_config_option":
		s.handleSetConfigOption(ctx, req)
	default:
		s.logger.Warn("unknown ACP method", "method", req.Method)
		s.writeError(req.ID, -32601, "Method not found", req.Method)
	}
}

func (s *Server) handleInitialize(req *JSONRPCRequest) {
	var params InitializeParams
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.writeError(req.ID, -32602, "Invalid params", err.Error())
			return
		}
	}
	clientName := "unknown"
	if params.ClientInfo != nil {
		clientName = params.ClientInfo.Name
	}
	s.clearURLs("", false)
	s.clientCapsMu.Lock()
	s.clientCaps = params.ClientCapabilities
	s.clientCapsMu.Unlock()
	s.logger.Info("ACP initialize", "client", clientName)

	result := InitializeResult{
		ProtocolVersion:   ProtocolVersion,
		AgentCapabilities: s.agentCapabilities(),
		AuthMethods:       s.negotiatedAuthMethods(params.ClientCapabilities),
		AgentInfo:         &Implementation{Name: s.agentInfo.Name, Version: s.agentInfo.Version},
	}
	if s.sessionMgr != nil {
		if factory, ok := s.sessionMgr.agentFactory.(interface{ SupportsMCPTransport(string) bool }); ok {
			result.AgentCapabilities.MCPCapabilities = &MCPCapabilities{HTTP: factory.SupportsMCPTransport("http"), SSE: factory.SupportsMCPTransport("sse")}
		}
	}

	s.writeResponse(req.ID, result)
}

func (s *Server) agentCapabilities() AgentCapabilities {
	caps := AgentCapabilities{PromptCapabilities: &PromptCapabilities{}, SessionCapabilities: &SessionCapabilities{}}
	if s.sessionMgr == nil {
		return caps
	}
	sm := s.sessionMgr
	_, durable := sm.sessionStore.(*noopStore)
	durable = !durable
	if durable {
		caps.SessionCapabilities.List = &SessionListCapabilities{}
		if _, ok := sm.agentFactory.(SessionRestoreFactory); ok {
			caps.LoadSession = true
			caps.SessionCapabilities.Resume = &SessionResumeCapabilities{}
		}
	}
	if _, ok := sm.agentFactory.(SessionLifecycleFactory); ok && durable {
		caps.SessionCapabilities.Fork = &SessionForkCapabilities{}
		caps.SessionCapabilities.Close = &SessionCloseCapabilities{}
		if _, ok := sm.sessionStore.(SessionMetaDeleter); ok {
			caps.SessionCapabilities.Delete = &SessionDeleteCapabilities{}
		}
	}
	if factory, ok := sm.agentFactory.(PromptCapabilitiesFactory); ok {
		caps.PromptCapabilities.Image = factory.SupportsPromptContent("image")
		caps.PromptCapabilities.EmbeddedContext = factory.SupportsPromptContent("resource") && factory.SupportsPromptContent("resource_link")
	}
	if factory, ok := sm.agentFactory.(AdditionalDirectoriesFactory); ok && factory.SupportsAdditionalDirectories() {
		caps.SessionCapabilities.AdditionalDirectories = &SessionAdditionalDirectoriesCapabilities{}
	}
	return caps
}

func (s *Server) negotiatedAuthMethods(caps *ClientCapabilities) []any {
	methods := make([]any, 0)
	for _, method := range s.authProv.AuthMethods() {
		if caps != nil && caps.Auth != nil && caps.Auth.Terminal {
			methods = append(methods, method)
			continue
		}
		raw, err := json.Marshal(method)
		if err != nil {
			continue
		}
		var value map[string]any
		if json.Unmarshal(raw, &value) != nil {
			continue
		}
		if value["type"] == "terminal" {
			delete(value, "type")
			delete(value, "args")
		}
		methods = append(methods, value)
	}
	return methods
}

func (s *Server) handleAuthenticate(req *JSONRPCRequest) {
	s.handleAuthenticateContext(context.Background(), req)
}

func (s *Server) handleAuthenticateContext(ctx context.Context, req *JSONRPCRequest) {
	var params AuthenticateParams
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.writeError(req.ID, -32602, "Invalid params", err.Error())
			return
		}
	}

	offered := false
	for _, method := range s.authProv.AuthMethods() {
		raw, err := json.Marshal(method)
		if err != nil {
			s.writeError(req.ID, -32603, "Invalid authentication configuration", err.Error())
			return
		}
		var option struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &option); err != nil {
			s.writeError(req.ID, -32603, "Invalid authentication configuration", err.Error())
			return
		}
		offered = offered || option.ID == params.MethodID
	}
	if params.MethodID == "" || !offered {
		s.writeError(req.ID, -32602, "Unknown authentication method", params.MethodID)
		return
	}
	authenticator, ok := s.authProv.(Authenticator)
	if !ok {
		s.writeError(req.ID, -32000, "Authentication required", "complete the advertised authentication flow outside this server")
		return
	}
	if err := authenticator.Authenticate(ctx, params.MethodID); err != nil {
		s.writeError(req.ID, -32000, "Authentication required", err.Error())
		return
	}
	s.authMu.Lock()
	s.authenticated = true
	s.authMu.Unlock()
	s.writeResponse(req.ID, AuthenticateResult{})
}

func (s *Server) handleNewSession(req *JSONRPCRequest) {
	s.handleNewSessionContext(context.Background(), req)
}

func sessionOptions(servers []any, meta map[string]json.RawMessage, directories ...[]string) (json.RawMessage, error) {
	var grants []string
	if len(directories) > 0 {
		grants = directories[0]
	}
	if len(servers) == 0 && len(meta) == 0 && len(grants) == 0 {
		return nil, nil
	}
	return json.Marshal(struct {
		MCPServers            []any                      `json:"mcpServers,omitempty"`
		Meta                  map[string]json.RawMessage `json:"_meta,omitempty"`
		AdditionalDirectories []string                   `json:"additionalDirectories,omitempty"`
	}{servers, meta, grants})
}

func (s *Server) validateSessionDirectories(cwd string, directories []string) error {
	for _, dir := range append([]string{cwd}, directories...) {
		if !filepath.IsAbs(dir) {
			return fmt.Errorf("session directories must be absolute: %q", dir)
		}
		info, err := os.Stat(dir)
		if err != nil {
			return fmt.Errorf("session directory %q: %w", dir, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("session directory is not a directory: %q", dir)
		}
	}
	if len(directories) != 0 {
		factory, ok := s.sessionMgr.agentFactory.(AdditionalDirectoriesFactory)
		if !ok || !factory.SupportsAdditionalDirectories() {
			return fmt.Errorf("additional directories are not supported")
		}
	}
	return nil
}

func (s *Server) handleNewSessionContext(ctx context.Context, req *JSONRPCRequest) {
	var params NewSessionParams
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.writeError(req.ID, -32602, "Invalid params", err.Error())
			return
		}
	}

	cwd := params.CWD
	if err := s.validateSessionDirectories(cwd, params.AdditionalDirectories); err != nil {
		s.writeError(req.ID, -32602, "Invalid cwd", err.Error())
		return
	}

	options, err := sessionOptions(params.MCPServers, params.Meta, params.AdditionalDirectories)
	if err != nil {
		s.writeError(req.ID, -32602, "Invalid session configuration", err.Error())
		return
	}
	state, err := s.sessionMgr.CreateSessionWithOptions(ctx, cwd, "", options)
	if err != nil {
		s.logger.Error("create session failed", "err", err)
		s.writeError(req.ID, -32603, "Internal error", err.Error())
		return
	}
	s.markUnprompted(state.SessionID)

	result := NewSessionResult{
		SessionID:     state.SessionID,
		Models:        s.buildModelState(state),
		Modes:         s.buildSessionModeState(state),
		ConfigOptions: s.buildConfigOptions(state),
	}

	s.writeResponse(req.ID, result)
	s.publishCommands(state)
	s.publishContextUsage(ctx, state)
}

func (s *Server) handleLoadSession(req *JSONRPCRequest) {
	s.handleLoadSessionContext(context.Background(), req)
}

func (s *Server) handleLoadSessionContext(ctx context.Context, req *JSONRPCRequest) {
	var params LoadSessionParams
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.writeError(req.ID, -32602, "Invalid params", err.Error())
			return
		}
	}

	if params.SessionID == "" || !filepath.IsAbs(params.CWD) {
		s.writeError(req.ID, -32602, "Invalid session setup", "sessionId and an absolute cwd are required")
		return
	}
	if err := s.validateSessionDirectories(params.CWD, params.AdditionalDirectories); err != nil {
		s.writeError(req.ID, -32602, "Invalid session directories", err.Error())
		return
	}
	options, err := sessionOptions(params.MCPServers, params.Meta, params.AdditionalDirectories)
	if err != nil {
		s.writeError(req.ID, -32602, "Invalid session configuration", err.Error())
		return
	}
	state, err := s.sessionMgr.RestoreSessionWithOptions(ctx, params.SessionID, params.CWD, options)
	if err != nil {
		s.writeSessionRestoreError(req.ID, err)
		return
	}

	result := LoadSessionResult{
		Models:        s.buildModelState(state),
		Modes:         s.buildSessionModeState(state),
		ConfigOptions: s.buildConfigOptions(state),
	}

	if err := s.replaySession(state); err != nil {
		s.logger.Error("replay ACP history", "session_id", state.SessionID, "error", err)
		_ = s.sessionMgr.CloseSession(ctx, state.SessionID)
		s.writeError(req.ID, -32603, "Invalid persisted session history", err.Error())
		return
	}
	s.writeResponse(req.ID, result)
	s.publishCommands(state)
	s.publishContextUsage(ctx, state)
}

func (s *Server) handleResumeSession(req *JSONRPCRequest) {
	s.handleResumeSessionContext(context.Background(), req)
}

func (s *Server) writeSessionRestoreError(id any, err error) {
	var missing interface{ ACPSessionNotFound() bool }
	if errors.Is(err, ErrSessionNotFound) || (errors.As(err, &missing) && missing.ACPSessionNotFound()) {
		s.writeError(id, -32002, "Session not found", err.Error())
	} else {
		s.writeError(id, -32603, "Session restore failed", err.Error())
	}
}

func (s *Server) handleResumeSessionContext(ctx context.Context, req *JSONRPCRequest) {
	var params ResumeSessionParams
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.writeError(req.ID, -32602, "Invalid params", err.Error())
			return
		}
	}

	if params.SessionID == "" || !filepath.IsAbs(params.CWD) {
		s.writeError(req.ID, -32602, "Invalid session setup", "sessionId and an absolute cwd are required")
		return
	}
	if err := s.validateSessionDirectories(params.CWD, params.AdditionalDirectories); err != nil {
		s.writeError(req.ID, -32602, "Invalid session directories", err.Error())
		return
	}
	options, err := sessionOptions(params.MCPServers, params.Meta, params.AdditionalDirectories)
	if err != nil {
		s.writeError(req.ID, -32602, "Invalid session configuration", err.Error())
		return
	}
	state, err := s.sessionMgr.RestoreSessionWithOptions(ctx, params.SessionID, params.CWD, options)
	if err != nil {
		s.writeSessionRestoreError(req.ID, err)
		return
	}

	result := ResumeSessionResult{
		SessionID:     state.SessionID,
		Models:        s.buildModelState(state),
		Modes:         s.buildSessionModeState(state),
		ConfigOptions: s.buildConfigOptions(state),
	}

	s.writeResponse(req.ID, result)
	s.publishCommands(state)
	s.publishContextUsage(ctx, state)
}

func (s *Server) handleForkSession(req *JSONRPCRequest) {
	s.handleForkSessionContext(context.Background(), req)
}

func (s *Server) handleForkSessionContext(ctx context.Context, req *JSONRPCRequest) {
	if s.agentCapabilities().SessionCapabilities.Fork == nil {
		s.writeError(req.ID, -32601, "Method not supported", "session forking is not advertised")
		return
	}
	var params ForkSessionParams
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.writeError(req.ID, -32602, "Invalid params", err.Error())
			return
		}
	}

	if params.SessionID == "" {
		s.writeError(req.ID, -32602, "Invalid session setup", "sessionId is required")
		return
	}
	if err := s.validateSessionDirectories(params.CWD, params.AdditionalDirectories); err != nil {
		s.writeError(req.ID, -32602, "Invalid session directories", err.Error())
		return
	}
	options, err := sessionOptions(params.MCPServers, params.Meta, params.AdditionalDirectories)
	if err != nil {
		s.writeError(req.ID, -32602, "Invalid session configuration", err.Error())
		return
	}

	state, err := s.sessionMgr.ForkSessionWithOptions(ctx, params.SessionID, params.CWD, options)
	if err != nil {
		s.logger.Error("fork session failed", "err", err)
		s.writeSessionRestoreError(req.ID, err)
		return
	}

	result := ForkSessionResult{
		SessionID:     state.SessionID,
		Models:        s.buildModelState(state),
		Modes:         s.buildSessionModeState(state),
		ConfigOptions: s.buildConfigOptions(state),
	}

	s.writeResponse(req.ID, result)
	s.publishCommands(state)
	s.publishContextUsage(ctx, state)
}

func (s *Server) handleSessionRelease(ctx context.Context, req *JSONRPCRequest) {
	caps := s.agentCapabilities().SessionCapabilities
	if (req.Method == "session/delete" && caps.Delete == nil) || (req.Method == "session/close" && caps.Close == nil) {
		s.writeError(req.ID, -32601, "Method not supported", req.Method+" is not advertised")
		return
	}
	var params CloseSessionParams
	if err := json.Unmarshal(req.Params, &params); err != nil || params.SessionID == "" {
		s.writeError(req.ID, -32602, "Invalid params", "sessionId is required")
		return
	}
	var err error
	if req.Method == "session/delete" {
		s.clearUnprompted(params.SessionID)
		err = s.sessionMgr.DeleteSession(ctx, params.SessionID)
	} else if s.takeUnprompted(params.SessionID) {
		err = s.sessionMgr.closeOrDiscardUnpromptedSession(ctx, params.SessionID)
	} else {
		err = s.sessionMgr.CloseSession(ctx, params.SessionID)
	}
	if err != nil {
		s.writeError(req.ID, -32603, "Session lifecycle failed", err.Error())
		return
	}
	s.clearURLs(params.SessionID, false)
	s.writeResponse(req.ID, struct{}{})
}

func (s *Server) markUnprompted(sessionID string) {
	if sessionID == "" {
		return
	}
	s.unpromptedMu.Lock()
	if s.unprompted == nil {
		s.unprompted = make(map[string]struct{})
	}
	s.unprompted[sessionID] = struct{}{}
	s.unpromptedMu.Unlock()
}

func (s *Server) clearUnprompted(sessionID string) {
	s.unpromptedMu.Lock()
	delete(s.unprompted, sessionID)
	s.unpromptedMu.Unlock()
}

func (s *Server) takeUnprompted(sessionID string) bool {
	s.unpromptedMu.Lock()
	_, ok := s.unprompted[sessionID]
	delete(s.unprompted, sessionID)
	s.unpromptedMu.Unlock()
	return ok
}

func (s *Server) handleListSessions(req *JSONRPCRequest) {
	s.handleListSessionsContext(context.Background(), req)
}

func (s *Server) handleListSessionsContext(ctx context.Context, req *JSONRPCRequest) {
	var params ListSessionsParams
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.writeError(req.ID, -32602, "Invalid params", err.Error())
			return
		}
	}

	if params.CWD != "" {
		if err := s.validateSessionDirectories(params.CWD, nil); err != nil {
			s.writeError(req.ID, -32602, "Invalid cwd", err.Error())
			return
		}
	}
	sessions, err := s.sessionMgr.ListSessionsContext(ctx, params.CWD)
	if err != nil {
		s.logger.Error("list ACP sessions", "error", err)
		s.writeError(req.ID, -32603, "Failed to list sessions", err.Error())
		return
	}
	sort.Slice(sessions, func(i, j int) bool {
		if sessions[i].UpdatedAt == sessions[j].UpdatedAt {
			return sessions[i].SessionID > sessions[j].SessionID
		}
		return sessions[i].UpdatedAt > sessions[j].UpdatedAt
	})
	if params.Cursor != "" {
		data, err := base64.RawURLEncoding.DecodeString(params.Cursor)
		var cursor []string
		if err != nil || json.Unmarshal(data, &cursor) != nil || len(cursor) != 2 || cursor[1] == "" {
			s.writeError(req.ID, -32602, "Invalid cursor", "invalid session list cursor")
			return
		}
		start := sort.Search(len(sessions), func(i int) bool {
			return sessions[i].UpdatedAt < cursor[0] || (sessions[i].UpdatedAt == cursor[0] && sessions[i].SessionID < cursor[1])
		})
		sessions = sessions[start:]
	}

	result := ListSessionsResult{
		Sessions: sessions,
	}
	if len(sessions) > 100 {
		result.Sessions = sessions[:100]
		last := result.Sessions[len(result.Sessions)-1]
		cursor, _ := json.Marshal([]string{last.UpdatedAt, last.SessionID})
		result.NextCursor = base64.RawURLEncoding.EncodeToString(cursor)
	}

	s.writeResponse(req.ID, result)
}

func (s *Server) handlePrompt(ctx context.Context, req *JSONRPCRequest) {
	var params struct {
		SessionID string            `json:"sessionId"`
		Prompt    []json.RawMessage `json:"prompt"`
	}
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.writeError(req.ID, -32602, "Invalid params", err.Error())
			return
		}
	}

	state := s.sessionMgr.GetSession(params.SessionID)
	if state == nil {
		s.logger.Error("prompt session not found", "session_id", params.SessionID)
		s.writeError(req.ID, -32002, "Session not found", params.SessionID)
		return
	}

	if state.IsRunning() {
		s.writeError(req.ID, -32000, "Session already running", "cancel the active prompt before starting another")
		return
	}
	s.clearUnprompted(params.SessionID)
	var supports func(string) bool
	if factory, ok := s.sessionMgr.agentFactory.(PromptCapabilitiesFactory); ok {
		if _, rich := state.Agent.(RichPromptAgent); rich {
			supports = factory.SupportsPromptContent
		}
	}
	message, err := parsePrompt(params.Prompt, supports)
	if err != nil {
		s.writeError(req.ID, -32602, "Invalid prompt", err.Error())
		return
	}
	userText := message.UserInputText()
	modelContent := agentcore.MessageCollapseForLLM(message, false)
	if len(message.Blocks) > 0 && modelContent.Content == "" && len(modelContent.Blocks) == 0 && strings.TrimSpace(userText) == "" {
		for _, block := range message.Blocks {
			if block.AudienceOnly(agentcore.RoleUser) && block.Text != "" {
				s.writeError(req.ID, -32602, "Invalid prompt", "prompt contains no model-visible content")
				return
			}
		}
	}
	if len(message.Blocks) == 0 || (strings.TrimSpace(modelContent.Content) == "" && len(message.Blocks) == 1 && message.Blocks[0].Kind == agentcore.BlockKindText) {
		s.writeResponse(req.ID, PromptResponse{StopReason: "end_turn"})
		return
	}
	agentCtx, cancel := context.WithCancel(ctx)
	state, finishPrompt, err := s.sessionMgr.beginPrompt(params.SessionID, cancel)
	if err != nil {
		cancel()
		s.writeError(req.ID, -32000, "Session already running", err.Error())
		return
	}
	commandAgent, command, commandArgs, err := promptCommand(state.Agent, message)
	if err != nil {
		cancel()
		finishPrompt()
		s.writeError(req.ID, -32602, "Invalid command prompt", err.Error())
		return
	}
	// Route tool-call authorization to the client (editor) when supported.
	requestPlannedPermission := func(callCtx context.Context, toolCallID, name string, rawInput any, previews json.RawMessage) bool {
		sid := params.SessionID
		args := toolInputMap(rawInput)
		content, err := permissionDiffContent(previews)
		if err != nil {
			s.logger.Warn("invalid ACP permission preview", "tool", name, "error", err)
			return false
		}
		outcome, err := s.requestPermissionContext(callCtx, sid, PermissionToolCall{
			ToolCallID: toolCallID,
			Title:      BuildToolTitle(name, args),
			Kind:       ToolKind(name),
			Status:     "pending",
			RawInput:   rawInput,
			Locations:  toolLocations(state.CWD, name, args),
			Content:    content,
		}, DefaultPermissionOptions())
		if err != nil {
			s.logger.Warn("ACP permission request failed", "tool", name, "error", err)
		}
		if err != nil || outcome == nil || outcome.Outcome != "selected" {
			return false // error/cancelled → deny (these are dangerous-tool gates)
		}
		if outcome.OptionID != "allow_once" && outcome.OptionID != "reject_once" {
			s.logger.Warn("client selected an unoffered ACP permission option", "option", outcome.OptionID)
		}
		return outcome.OptionID == "allow_once"
	}
	requestPermission := func(callCtx context.Context, toolCallID, name string, rawInput any) bool {
		return requestPlannedPermission(callCtx, toolCallID, name, rawInput, nil)
	}
	if pa, ok := state.Agent.(PlannedPermissionAware); ok {
		pa.SetPlannedPermissionRequesterContext(requestPlannedPermission)
	} else if pa, ok := state.Agent.(ContextPermissionAware); ok {
		pa.SetPermissionRequesterContext(requestPermission)
	} else if pa, ok := state.Agent.(PermissionAware); ok {
		pa.SetPermissionRequester(func(toolCallID, name string, rawInput any) bool {
			return requestPermission(agentCtx, toolCallID, name, rawInput)
		})
	}

	// Route file reads/writes through the editor when the client supports it.
	if fsa, ok := state.Agent.(FileSystemAware); ok && s.clientSupportsFS() {
		fsa.SetFileSystem(&sessionFS{server: s, sessionID: params.SessionID, ctx: agentCtx})
	}
	if aware, ok := state.Agent.(FormElicitationAware); ok {
		aware.SetFormElicitationRequester(func(callCtx context.Context, message string, schema json.RawMessage) (json.RawMessage, error) {
			if err := agentCtx.Err(); err != nil {
				return nil, err
			}
			return s.requestForm(callCtx, params.SessionID, state.Agent.Core().ToolCallIDForContext(callCtx), message, schema)
		})
	}
	if aware, ok := state.Agent.(URLElicitationAware); ok {
		owner := state.Agent.Core()
		aware.SetURLElicitationRequester(func(callCtx context.Context, message, url string) (json.RawMessage, error) {
			if err := agentCtx.Err(); err != nil {
				return nil, err
			}
			return s.requestURL(callCtx, params.SessionID, owner.ToolCallIDForContext(callCtx), message, url)
		}, func(completeCtx context.Context, id string) error {
			if state.Agent.Core() != owner || s.sessionMgr.GetSession(params.SessionID) != state {
				return fmt.Errorf("URL elicitation owner was replaced or removed")
			}
			return s.completeURL(completeCtx, params.SessionID, id)
		}, func(id string) { s.abandonURL(params.SessionID, id) })
	}

	s.logger.Info("ACP prompt", "session_id", params.SessionID, "text", truncateStr(userText, 100))

	if commandAgent == nil {
		publishPrompt(params.SessionID, message, s.writeNotification)
	}

	core := state.Agent.Core()
	usage := newPromptUsage(state.Agent)
	unregisterUsage := core.On(agentcore.EventObservedUsage, usage.observe)
	unregisterCompaction := s.registerCompactionEvents(state)
	var streamedOutput atomic.Bool
	var lastFinish atomic.Value
	unregisterEvents := registerEventListeners(params.SessionID, core, state.CWD, func(method string, p any) {
		if notification, ok := p.(SessionNotification); ok && notification.Update.SessionUpdate == "agent_message_chunk" {
			streamedOutput.Store(true)
		}
		s.sendNotification(params.SessionID, method, p)
	})
	unregisterFinish := core.On(agentcore.EventModelOutputAccepted, func(event agentcore.Event) {
		if accepted, ok := event.(*agentcore.ModelOutputAcceptedEvent); ok {
			lastFinish.Store(accepted.FinishReason)
		}
	})

	s.prompts.Add(1)
	go func() {
		defer s.prompts.Done()
		defer finishPrompt()
		defer cancel()
		defer unregisterUsage()
		defer unregisterEvents()
		defer unregisterFinish()
		defer unregisterCompaction()

		var result string
		var err error
		if commandAgent != nil {
			err = commandAgent.RunCommand(agentCtx, command, commandArgs)
			core.FlushEvents()
		} else if rich, ok := state.Agent.(RichPromptAgent); ok {
			result, err = rich.RunWithMessage(agentCtx, message)
		} else {
			result, err = state.Agent.Run(agentCtx, userText)
		}
		if err != nil {
			s.logger.Error("agent run failed", "err", err)
		}

		if err == nil && agentCtx.Err() == nil && result != "" && !streamedOutput.Load() {
			s.sendNotification(params.SessionID, "session/update", SessionNotification{
				SessionID: params.SessionID,
				Update: SessionUpdate{
					SessionUpdate: "agent_message_chunk",
					MessageID:     rand.Text(),
					Content:       TextContentBlock{Type: "text", Text: result},
				},
			})
		}

		unregisterEvents()
		unregisterUsage()
		unregisterFinish()
		unregisterCompaction()
		report, meta := usage.result()
		s.publishContextUsage(ctx, state)
		if agentCtx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			s.writeResponse(req.ID, PromptResponse{StopReason: "cancelled", Usage: report, Meta: meta})
		} else if err != nil {
			s.writeError(req.ID, -32603, "Agent execution failed", map[string]any{"message": err.Error(), "usage": report, "_meta": meta})
		} else {
			reason := "end_turn"
			if finish, _ := lastFinish.Load().(string); finish == "length" {
				reason = "max_tokens"
			} else if finish == "content_filter" {
				reason = "refusal"
			}
			s.writeResponse(req.ID, PromptResponse{StopReason: reason, Usage: report, Meta: meta})
		}
	}()
}

func (s *Server) handleCancel(req *JSONRPCRequest) {
	var params CancelParams
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.logger.Warn("invalid session/cancel notification", "error", err)
			return
		}
	}
	if params.SessionID == "" {
		s.logger.Warn("invalid session/cancel notification", "error", "missing sessionId")
		return
	}

	state := s.sessionMgr.GetSession(params.SessionID)
	s.clearURLs(params.SessionID, false)
	if state != nil {
		state.Cancel()
		s.logger.Info("ACP session cancelled", "session_id", params.SessionID)
	}

}

func (s *Server) handleSetMode(ctx context.Context, req *JSONRPCRequest) {
	var params SetSessionModeParams
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.writeError(req.ID, -32602, "Invalid params", err.Error())
			return
		}
	}

	state := s.sessionMgr.GetSession(params.SessionID)
	if state == nil {
		s.writeError(req.ID, -32002, "Session not found", params.SessionID)
		return
	}
	if state.IsRunning() {
		s.writeError(req.ID, -32003, "Session is running", "stop the current run before switching")
		return
	}
	if err := s.applySelection(ctx, state, "mode", params.ModeID); err != nil {
		s.writeError(req.ID, -32003, "Update mode failed", err.Error())
		return
	}
	s.publishConfig(state)
	s.publishContextUsage(ctx, state)
	s.writeResponse(req.ID, struct{}{})
}

func (s *Server) handleSetModel(ctx context.Context, req *JSONRPCRequest) {
	var params SetSessionModelParams
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.writeError(req.ID, -32602, "Invalid params", err.Error())
			return
		}
	}

	state := s.sessionMgr.GetSession(params.SessionID)
	if state == nil {
		s.writeError(req.ID, -32002, "Session not found", params.SessionID)
		return
	}

	if state.IsRunning() {
		s.writeError(req.ID, -32003, "Session is running", "stop the current run before switching")
		return
	}
	if err := s.applySelection(ctx, state, "model", params.ModelID); err != nil {
		s.writeError(req.ID, -32003, "Update model failed", err.Error())
		return
	}
	s.publishConfig(state)
	s.publishContextUsage(ctx, state)
	s.writeResponse(req.ID, struct{}{})
}

func rebuildSessionAgent(ctx context.Context, instance AgentInstance, mode, model string) error {
	if r, ok := instance.(ContextRebuildable); ok {
		return r.RebuildContext(ctx, mode, model)
	}
	if r, ok := instance.(Rebuildable); ok {
		return r.Rebuild(mode, model)
	}
	return nil
}

func supportsRuntimeRebuild(instance AgentInstance) bool {
	_, contextual := instance.(ContextRebuildable)
	_, legacy := instance.(Rebuildable)
	return contextual || legacy
}

func (s *Server) buildModelState(state *sessionState) *SessionModelState {
	if state == nil {
		return nil
	}
	result := &SessionModelState{
		AvailableModels: []ModelInfo{
			{
				ModelID:     state.Model,
				Name:        state.Model,
				Description: "current",
			},
		},
		CurrentModelID: state.Model,
	}
	if factory, ok := s.sessionMgr.agentFactory.(interface{ AvailableModels() []ModelInfo }); ok {
		for _, model := range factory.AvailableModels() {
			if model.ModelID != state.Model {
				result.AvailableModels = append(result.AvailableModels, model)
			}
		}
	}
	return result
}

func (s *Server) buildModeState() *SessionModeState {
	modes := s.sessionMgr.agentFactory.AvailableModes()
	return &SessionModeState{
		CurrentModeID:  s.sessionMgr.agentFactory.DefaultMode(),
		AvailableModes: modes,
	}
}

func (s *Server) buildSessionModeState(state *sessionState) *SessionModeState {
	result := s.buildModeState()
	result.CurrentModeID = state.Mode
	return result
}

func (s *Server) sendNotification(sessionID string, method string, params any) {
	s.writeNotification(method, params)
}

type noopAuthProvider struct{}

func (n *noopAuthProvider) AuthMethods() []any {
	return []any{}
}
