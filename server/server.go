package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/covoyage/covonaut/agentcore"
	"github.com/covoyage/covonaut/agui"
	"github.com/covoyage/covonaut/session"
	"github.com/covoyage/covonaut/skill"
)

// Server exposes an Agent as an HTTP/SSE API.
type Server struct {
	mu                  sync.RWMutex
	config              agentcore.Config
	eventBus            *agentcore.EventBus
	cors                CORSConfig
	authToken           string
	allowUnauthSkillAPI bool
	srv                 *http.Server

	poolMu      sync.Mutex
	poolClosed  bool
	agentPool   map[string]*pooledAgent // threadID -> cached agent entry
	threadGates map[string]*threadGate  // threadID -> per-thread serialization gate
	poolLimit   int

	maxRequestBodyBytes int64
}

type pooledAgent struct {
	threadID string
	agent    *agentcore.Agent
	inUse    bool
	retired  bool
}

type threadGate struct {
	ch   chan struct{}
	refs int
}

type CORSConfig struct {
	AllowOrigins     []string
	AllowMethods     []string
	AllowHeaders     []string
	AllowCredentials bool
}

type threadStore interface {
	CreateThread(ctx context.Context) (*session.ThreadSnapshot, error)
	ListThreads(ctx context.Context) ([]session.Info, error)
	GetThread(ctx context.Context, key string) (*session.ThreadSnapshot, error)
	BranchThread(ctx context.Context, key, entryID string) (*session.ThreadSnapshot, error)
	GetThreadConfig(ctx context.Context, key string) (*agentcore.CallConfig, bool, error)
	SetThreadConfig(ctx context.Context, key string, cfg *agentcore.CallConfig) (*session.ThreadSnapshot, error)
	GetThreadThinking(ctx context.Context, key string) (*agentcore.ThinkingConfig, bool, error)
	SetThreadThinking(ctx context.Context, key string, cfg *agentcore.ThinkingConfig) (*session.ThreadSnapshot, error)
}

type BranchThreadRequest struct {
	EntryID string `json:"entry_id,omitempty"`
}

type ThreadThinkingRequest struct {
	Thinking *agentcore.ThinkingConfig `json:"thinking,omitempty"`
}

type ThreadThinkingResponse struct {
	ThreadID string                    `json:"thread_id"`
	Thinking *agentcore.ThinkingConfig `json:"thinking,omitempty"`
}

type ThreadConfigRequest struct {
	Config *agentcore.CallConfig `json:"config,omitempty"`
}

type ThreadConfigResponse struct {
	ThreadID string                `json:"thread_id"`
	Config   *agentcore.CallConfig `json:"config,omitempty"`
}

type SkillSummary struct {
	Name                   string            `json:"name"`
	Description            string            `json:"description"`
	FilePath               string            `json:"file_path"`
	BaseDir                string            `json:"base_dir"`
	DisableModelInvocation bool              `json:"disable_model_invocation,omitempty"`
	Metadata               map[string]string `json:"metadata,omitempty"`
	SelectedByDefault      bool              `json:"selected_by_default,omitempty"`
}

type SkillsResponse struct {
	Skills []SkillSummary `json:"skills"`
}

type SkillDiagnosticsResponse struct {
	Diagnostics []skill.Diagnostic `json:"diagnostics"`
}

type SkillRegistryStatusResponse struct {
	Skills                  []SkillSummary     `json:"skills"`
	ThreadID                string             `json:"thread_id,omitempty"`
	HasThreadConfig         bool               `json:"has_thread_config,omitempty"`
	SelectedSkills          []string           `json:"selected_skills,omitempty"`
	EffectiveSelectedSkills []string           `json:"effective_selected_skills,omitempty"`
	MissingSelectedSkills   []string           `json:"missing_selected_skills,omitempty"`
	AddedSkills             []string           `json:"added_skills,omitempty"`
	RemovedSkills           []string           `json:"removed_skills,omitempty"`
	UpdatedSkills           []string           `json:"updated_skills,omitempty"`
	AddedDiagnostics        []skill.Diagnostic `json:"added_diagnostics,omitempty"`
	RemovedDiagnostics      []skill.Diagnostic `json:"removed_diagnostics,omitempty"`
	SkillPaths              []string           `json:"skill_paths,omitempty"`
	Reloadable              bool               `json:"reloadable"`
	Diagnostics             []skill.Diagnostic `json:"diagnostics"`
	TotalSkills             int                `json:"total_skills"`
	VisibleSkills           int                `json:"visible_skills"`
	HiddenSkills            int                `json:"hidden_skills"`
	DiagnosticsCount        int                `json:"diagnostics_count"`
}

func New(cfg agentcore.Config) *Server {
	return &Server{
		config:              cfg,
		eventBus:            agentcore.NewEventBus(),
		agentPool:           make(map[string]*pooledAgent),
		threadGates:         make(map[string]*threadGate),
		poolLimit:           64,
		maxRequestBodyBytes: defaultMaxRequestBodyBytes,
	}
}

// SetAuthToken configures an optional Bearer token protecting /api/chat,
// /api/threads*, /api/states*, and /agui/{path}. Passing an empty string
// disables that middleware.
func (s *Server) SetAuthToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authToken = strings.TrimSpace(token)
}

// SetAllowUnauthenticatedSkillAPI explicitly opts in to serving /api/skills*
// without SkillAPIAuthToken. By default, /api/skills* fails closed with 401
// when SkillAPIAuthToken is empty.
func (s *Server) SetAllowUnauthenticatedSkillAPI(allow bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allowUnauthSkillAPI = allow
}

// SetCORS configures the CORS policy used by Handler().
func (s *Server) SetCORS(cfg CORSConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cors = CORSConfig{
		AllowOrigins:     agentcore.CloneStringSlice(cfg.AllowOrigins),
		AllowMethods:     agentcore.CloneStringSlice(cfg.AllowMethods),
		AllowHeaders:     agentcore.CloneStringSlice(cfg.AllowHeaders),
		AllowCredentials: cfg.AllowCredentials,
	}
}

// defaultMaxRequestBodyBytes caps the size of incoming JSON request bodies to
// guard against memory-exhaustion denial-of-service via oversized payloads.
const defaultMaxRequestBodyBytes = 10 << 20 // 10 MiB

const (
	defaultHTTPReadHeaderTimeout = 10 * time.Second
	defaultHTTPReadTimeout       = 30 * time.Second
	defaultHTTPIdleTimeout       = 2 * time.Minute
	defaultHTTPMaxHeaderBytes    = 1 << 20
)

// SetMaxRequestBodyBytes overrides the maximum accepted request body size in
// bytes. Values <= 0 reset it to the default (10 MiB).
func (s *Server) SetMaxRequestBodyBytes(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n <= 0 {
		n = defaultMaxRequestBodyBytes
	}
	s.maxRequestBodyBytes = n
}

// limitedBody wraps the request body with http.MaxBytesReader so that JSON
// decoding fails fast instead of buffering an unbounded payload into memory.
func (s *Server) limitedBody(w http.ResponseWriter, r *http.Request) io.Reader {
	s.mu.RLock()
	limit := s.maxRequestBodyBytes
	s.mu.RUnlock()
	if limit <= 0 {
		limit = defaultMaxRequestBodyBytes
	}
	return http.MaxBytesReader(w, r.Body, limit)
}

func (s *Server) On(t agentcore.EventType, h agentcore.EventHandler) func() {
	return s.eventBus.On(t, h)
}
func (s *Server) OnAll(h agentcore.EventHandler) func() { return s.eventBus.OnAll(h) }
func (s *Server) EmitEvent(e agentcore.Event)           { s.eventBus.Emit(e) }
func (s *Server) Close() {
	s.eventBus.Close()
	s.poolMu.Lock()
	s.poolClosed = true
	var toClose []*agentcore.Agent
	for key, entry := range s.agentPool {
		delete(s.agentPool, key)
		if entry.inUse {
			entry.retired = true
		} else if entry.agent != nil {
			entry.retired = true
			toClose = append(toClose, entry.agent)
		}
	}
	s.poolMu.Unlock()
	for _, agent := range toClose {
		agent.Close()
	}
}

// Handler returns an http.Handler wired with all routes.
// Mount it on your own mux or pass directly to http.ListenAndServe.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("POST /api/chat", s.requireAPIAuth(http.HandlerFunc(s.handleChat)))
	mux.HandleFunc("GET /api/skills", s.handleListSkills)
	mux.HandleFunc("GET /api/skills/diagnostics", s.handleSkillDiagnostics)
	mux.HandleFunc("GET /api/skills/events", s.handleSkillEvents)
	mux.HandleFunc("GET /api/skills/status", s.handleSkillStatus)
	mux.HandleFunc("POST /api/skills/reload", s.handleReloadSkills)
	mux.Handle("POST /api/threads", s.requireAPIAuth(http.HandlerFunc(s.handleCreateThread)))
	mux.Handle("GET /api/threads", s.requireAPIAuth(http.HandlerFunc(s.handleListThreads)))
	mux.Handle("GET /api/threads/{key}", s.requireAPIAuth(http.HandlerFunc(s.handleGetThread)))
	mux.Handle("GET /api/threads/{key}/config", s.requireAPIAuth(http.HandlerFunc(s.handleGetThreadConfig)))
	mux.Handle("PUT /api/threads/{key}/config", s.requireAPIAuth(http.HandlerFunc(s.handlePutThreadConfig)))
	mux.Handle("GET /api/threads/{key}/thinking", s.requireAPIAuth(http.HandlerFunc(s.handleGetThreadThinking)))
	mux.Handle("PUT /api/threads/{key}/thinking", s.requireAPIAuth(http.HandlerFunc(s.handlePutThreadThinking)))
	mux.Handle("POST /api/threads/{key}/branch", s.requireAPIAuth(http.HandlerFunc(s.handleBranchThread)))
	mux.Handle("DELETE /api/threads/{key}", s.requireAPIAuth(http.HandlerFunc(s.handleDeleteThread)))
	mux.Handle("GET /api/states", s.requireAPIAuth(http.HandlerFunc(s.handleListStates)))
	mux.Handle("GET /api/states/{key}", s.requireAPIAuth(http.HandlerFunc(s.handleGetState)))
	mux.Handle("DELETE /api/states/{key}", s.requireAPIAuth(http.HandlerFunc(s.handleDeleteState)))
	mux.Handle("/agui/{path}", s.requireAPIAuth(s.aguiHandler()))
	s.mu.RLock()
	corsCfg := s.cors
	s.mu.RUnlock()
	return withCORS(mux, corsCfg)
}

func (s *Server) requireAPIAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.RLock()
		token := s.authToken
		s.mu.RUnlock()
		if token == "" {
			next.ServeHTTP(w, r)
			return
		}
		auth := strings.TrimSpace(r.Header.Get("Authorization"))
		expected := "Bearer " + token
		if subtle.ConstantTimeCompare([]byte(auth), []byte(expected)) == 1 {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="api"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid authorization"})
	})
}

func (s *Server) aguiHandler() http.Handler {
	return agui.NewHandler(s.snapshotConfig())
}

func (s *Server) ListenAndServe(addr string) error {
	srv := s.newHTTPServer(addr)
	s.mu.Lock()
	s.srv = srv
	s.mu.Unlock()
	return srv.ListenAndServe()
}

func (s *Server) newHTTPServer(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: defaultHTTPReadHeaderTimeout,
		ReadTimeout:       defaultHTTPReadTimeout,
		IdleTimeout:       defaultHTTPIdleTimeout,
		MaxHeaderBytes:    defaultHTTPMaxHeaderBytes,
	}
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	srv := s.srv
	s.srv = nil
	s.mu.Unlock()
	var err error
	if srv != nil {
		err = srv.Shutdown(ctx)
	}
	s.Close()
	return err
}

// --- request / response types ---

type ChatRequest struct {
	Message        string                    `json:"message"`
	Stream         bool                      `json:"stream"`
	ThreadID       string                    `json:"thread_id,omitempty"`
	Model          string                    `json:"model,omitempty"`
	ResponseFormat *agentcore.ResponseFormat `json:"response_format,omitempty"`
	Thinking       *agentcore.ThinkingConfig `json:"thinking,omitempty"`
	Skills         []string                  `json:"skills,omitempty"`
}

type ChatResponse struct {
	Output   string `json:"output"`
	ThreadID string `json:"thread_id,omitempty"`
	Error    string `json:"error,omitempty"`
}

// --- chat handler ---

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	var req ChatRequest
	if err := json.NewDecoder(s.limitedBody(w, r)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ChatResponse{Error: "invalid request body"})
		return
	}
	threadID, err := s.ensureThreadID(r.Context(), req.ThreadID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ChatResponse{Error: err.Error()})
		return
	}
	req.ThreadID = threadID
	if req.Message == "" {
		writeJSON(w, http.StatusBadRequest, ChatResponse{ThreadID: req.ThreadID, Error: "message is required"})
		return
	}

	if req.Stream {
		s.handleStreamChat(w, r, req)
	} else {
		s.handleSyncChat(w, r, req)
	}
}

func (s *Server) handleSyncChat(w http.ResponseWriter, r *http.Request, req ChatRequest) {
	unlock, err := s.acquireThread(r.Context(), req.ThreadID)
	if err != nil {
		writeJSON(w, http.StatusRequestTimeout, ChatResponse{
			ThreadID: req.ThreadID,
			Error:    err.Error(),
		})
		return
	}
	defer unlock()

	agent, entry, err := s.loadAgent(r.Context(), req.ThreadID, requestCallConfig(req))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ChatResponse{
			ThreadID: req.ThreadID,
			Error:    err.Error(),
		})
		return
	}

	output, err := agent.Run(r.Context(), req.Message)
	if saveErr := s.saveAgentState(r.Context(), agent, req.ThreadID); saveErr != nil && err == nil {
		err = saveErr
	}
	s.releaseAgent(agent, entry, req.ThreadID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ChatResponse{
			ThreadID: req.ThreadID,
			Error:    err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, ChatResponse{Output: output, ThreadID: req.ThreadID})
}

func (s *Server) handleStreamChat(w http.ResponseWriter, r *http.Request, req ChatRequest) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, ChatResponse{Error: "streaming not supported"})
		return
	}

	unlock, err := s.acquireThread(r.Context(), req.ThreadID)
	if err != nil {
		writeJSON(w, http.StatusRequestTimeout, ChatResponse{
			ThreadID: req.ThreadID,
			Error:    err.Error(),
		})
		return
	}
	defer unlock()

	agent, entry, err := s.loadAgent(r.Context(), req.ThreadID, requestCallConfig(req))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ChatResponse{
			ThreadID: req.ThreadID,
			Error:    err.Error(),
		})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// dead marks the connection as unwritable (client disconnect, marshal
	// failure, underlying write error). Once set, subsequent writeSSE calls
	// short-circuit — no point doing further work on a dead connection, and
	// continuing to write would just spam the log. Guarded by the writeSSE
	// mutex + atomic for lock-free reads from the handler path.
	var dead atomic.Bool
	var mu sync.Mutex
	writeSSE := func(eventType string, data any) {
		if dead.Load() {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if dead.Load() {
			return
		}
		payload, err := json.Marshal(data)
		if err != nil {
			log.Printf("server: SSE marshal error (event=%s): %v", eventType, err)
			dead.Store(true)
			return
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventType, payload); err != nil {
			log.Printf("server: SSE write error (event=%s): %v", eventType, err)
			dead.Store(true)
			return
		}
		flusher.Flush()
	}

	// Register the SSE writer as a scoped handler on the agent's event bus.
	// The handler is unregistered BEFORE the agent is released back to the
	// pool — not just via defer. If we relied on defer alone, there would be
	// a window between releaseAgent (agent back in pool) and the deferred
	// unregister (runs at function return): a concurrent request on the same
	// thread could reuse the agent and its events would flow into this dead
	// ResponseWriter. Unregistering before release closes that window.
	// The defer is kept as an idempotent safety net.
	unregister := agent.OnAll(func(e agentcore.Event) {
		writeSSE(string(e.EventKind()), streamEventPayload(req.ThreadID, e))
	})
	defer unregister()
	agent.EmitExtensionSnapshots()

	output, runErr := agent.Run(r.Context(), req.Message)
	saveErr := s.saveAgentState(r.Context(), agent, req.ThreadID)
	if saveErr != nil && runErr == nil {
		runErr = saveErr
	}
	unregister() // detach BEFORE releasing — see comment above
	s.releaseAgent(agent, entry, req.ThreadID)

	done := StreamDoneEvent{
		Schema:   streamSchemaChatDone,
		Type:     "done",
		ThreadID: req.ThreadID,
		Output:   output,
	}
	if runErr != nil {
		done.Error = runErr.Error()
	}
	writeSSE("done", done)
}

// --- state handlers ---

func (s *Server) handleCreateThread(w http.ResponseWriter, r *http.Request) {
	ts, ok := s.threadStore()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "thread store not configured"})
		return
	}
	thread, err := ts.CreateThread(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, thread)
}

func (s *Server) handleListThreads(w http.ResponseWriter, r *http.Request) {
	ts, ok := s.threadStore()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "thread store not configured"})
		return
	}
	threads, err := ts.ListThreads(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"threads": threads})
}

func (s *Server) handleListSkills(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeSkillAPI(w, r, false) {
		return
	}
	writeJSON(w, http.StatusOK, SkillsResponse{
		Skills: s.skillSummaries(),
	})
}

func (s *Server) handleSkillDiagnostics(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeSkillAPI(w, r, false) {
		return
	}
	cfg := s.snapshotConfig()
	writeJSON(w, http.StatusOK, SkillDiagnosticsResponse{
		Diagnostics: cloneSkillDiagnostics(cfg.SkillDiagnostics),
	})
}

func (s *Server) handleSkillStatus(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeSkillAPI(w, r, false) {
		return
	}
	cfg := s.snapshotConfig()
	threadID := strings.TrimSpace(r.URL.Query().Get("thread_id"))
	selectedSkills := agentcore.CloneStringSlice(cfg.SelectedSkills)
	effectiveSkills := agentcore.CloneStringSlice(cfg.SelectedSkills)
	hasThreadConfig := false
	if threadID != "" {
		threadCfg, ok, err := s.threadCallConfig(r.Context(), threadID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		hasThreadConfig = ok
		effectiveSkills = effectiveSkillSelection(cfg.SelectedSkills, threadCfg)
	}
	skills := skillSummariesFor(cfg.AvailableSkills, selectedSkills)
	diagnostics := cloneSkillDiagnostics(cfg.SkillDiagnostics)
	_, missing := skill.ResolveSelection(cfg.AvailableSkills, effectiveSkills)
	var visible, hidden int
	for _, item := range skills {
		if item.DisableModelInvocation {
			hidden++
		} else {
			visible++
		}
	}
	writeJSON(w, http.StatusOK, SkillRegistryStatusResponse{
		Skills:                  skills,
		ThreadID:                threadID,
		HasThreadConfig:         hasThreadConfig,
		SelectedSkills:          selectedSkills,
		EffectiveSelectedSkills: effectiveSkills,
		MissingSelectedSkills:   missing,
		SkillPaths:              agentcore.CloneStringSlice(cfg.SkillPaths),
		Reloadable:              len(cfg.SkillPaths) > 0,
		Diagnostics:             diagnostics,
		TotalSkills:             len(skills),
		VisibleSkills:           visible,
		HiddenSkills:            hidden,
		DiagnosticsCount:        len(diagnostics),
	})
}

func (s *Server) handleSkillEvents(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeSkillAPI(w, r, false) {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming not supported"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	var dead atomic.Bool
	var mu sync.Mutex
	writeSSE := func(eventType string, data any) {
		if dead.Load() {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if dead.Load() {
			return
		}
		payload, err := json.Marshal(data)
		if err != nil {
			log.Printf("server: SSE marshal error (event=%s): %v", eventType, err)
			dead.Store(true)
			return
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventType, payload); err != nil {
			log.Printf("server: SSE write error (event=%s): %v", eventType, err)
			dead.Store(true)
			return
		}
		flusher.Flush()
	}

	writeSSE("skills_snapshot", skillSnapshotEventPayload(s.snapshotConfig()))

	ch := make(chan agentcore.Event, 8)
	unsub := s.On(agentcore.EventSkillsReloaded, func(e agentcore.Event) {
		select {
		case ch <- e:
		default:
		}
	})
	defer unsub()

	mu.Lock()
	if !dead.Load() {
		if _, err := fmt.Fprint(w, ": connected\n\n"); err != nil {
			dead.Store(true)
			mu.Unlock()
			return
		}
		flusher.Flush()
	}
	mu.Unlock()
	for {
		if dead.Load() {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case e := <-ch:
			writeSSE(string(e.EventKind()), streamEventPayload("", e))
		}
	}
}

func (s *Server) handleReloadSkills(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeSkillAPI(w, r, true) {
		return
	}
	cfg := s.snapshotConfig()
	if len(cfg.SkillPaths) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "skill reload not configured"})
		return
	}
	skills, diagnostics, err := skill.Load(cfg.SkillPaths...)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.mu.Lock()
	oldSkills := cloneSkills(s.config.AvailableSkills)
	oldDiagnostics := cloneSkillDiagnostics(s.config.SkillDiagnostics)
	s.config.AvailableSkills = cloneSkills(skills)
	s.config.SkillDiagnostics = cloneSkillDiagnostics(diagnostics)
	s.mu.Unlock()
	cfg = s.snapshotConfig()
	skillsSummary := skillSummariesFor(cfg.AvailableSkills, cfg.SelectedSkills)
	oldSkillSummaries := skillSummariesFor(oldSkills, cfg.SelectedSkills)
	addedSkills, removedSkills, updatedSkills := diffSkillSummaries(oldSkillSummaries, skillsSummary)
	addedDiagnostics, removedDiagnostics := diffSkillDiagnostics(oldDiagnostics, cfg.SkillDiagnostics)
	var visible, hidden int
	for _, item := range skillsSummary {
		if item.DisableModelInvocation {
			hidden++
		} else {
			visible++
		}
	}
	_, missing := skill.ResolveSelection(cfg.AvailableSkills, cfg.SelectedSkills)
	s.EmitEvent(agentcore.NewSkillsReloadedEvent(
		cfg.SkillPaths,
		len(skillsSummary),
		visible,
		hidden,
		len(cfg.SkillDiagnostics),
		addedSkills,
		removedSkills,
		updatedSkills,
		addedDiagnostics,
		removedDiagnostics,
	))
	writeJSON(w, http.StatusOK, SkillRegistryStatusResponse{
		Skills:                  skillsSummary,
		SelectedSkills:          agentcore.CloneStringSlice(cfg.SelectedSkills),
		EffectiveSelectedSkills: agentcore.CloneStringSlice(cfg.SelectedSkills),
		MissingSelectedSkills:   missing,
		AddedSkills:             addedSkills,
		RemovedSkills:           removedSkills,
		UpdatedSkills:           updatedSkills,
		AddedDiagnostics:        addedDiagnostics,
		RemovedDiagnostics:      removedDiagnostics,
		SkillPaths:              agentcore.CloneStringSlice(cfg.SkillPaths),
		Reloadable:              true,
		Diagnostics:             cloneSkillDiagnostics(cfg.SkillDiagnostics),
		TotalSkills:             len(skillsSummary),
		VisibleSkills:           visible,
		HiddenSkills:            hidden,
		DiagnosticsCount:        len(cfg.SkillDiagnostics),
	})
}

func (s *Server) handleGetThread(w http.ResponseWriter, r *http.Request) {
	ts, ok := s.threadStore()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "thread store not configured"})
		return
	}
	thread, err := ts.GetThread(r.Context(), r.PathValue("key"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, thread)
}

func (s *Server) handleDeleteThread(w http.ResponseWriter, r *http.Request) {
	store := s.snapshotConfig().Store
	if store == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no store configured"})
		return
	}
	if _, ok := s.threadStore(); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "thread store not configured"})
		return
	}
	if err := store.Delete(r.Context(), r.PathValue("key")); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleGetThreadConfig(w http.ResponseWriter, r *http.Request) {
	ts, ok := s.threadStore()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "thread store not configured"})
		return
	}
	key := r.PathValue("key")
	cfg, _, err := ts.GetThreadConfig(r.Context(), key)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, ThreadConfigResponse{
		ThreadID: key,
		Config:   agentcore.CloneCallConfig(cfg),
	})
}

func (s *Server) handlePutThreadConfig(w http.ResponseWriter, r *http.Request) {
	ts, ok := s.threadStore()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "thread store not configured"})
		return
	}
	var req ThreadConfigRequest
	if err := json.NewDecoder(s.limitedBody(w, r)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	thread, err := ts.SetThreadConfig(r.Context(), r.PathValue("key"), req.Config)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, ThreadConfigResponse{
		ThreadID: thread.Info.ID,
		Config:   agentcore.CloneCallConfig(thread.Config),
	})
}

func (s *Server) handleGetThreadThinking(w http.ResponseWriter, r *http.Request) {
	ts, ok := s.threadStore()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "thread store not configured"})
		return
	}
	key := r.PathValue("key")
	thinking, _, err := ts.GetThreadThinking(r.Context(), key)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, ThreadThinkingResponse{
		ThreadID: key,
		Thinking: cloneThinkingConfig(thinking),
	})
}

func (s *Server) handlePutThreadThinking(w http.ResponseWriter, r *http.Request) {
	ts, ok := s.threadStore()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "thread store not configured"})
		return
	}
	var req ThreadThinkingRequest
	if err := json.NewDecoder(s.limitedBody(w, r)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	thread, err := ts.SetThreadThinking(r.Context(), r.PathValue("key"), req.Thinking)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, ThreadThinkingResponse{
		ThreadID: thread.Info.ID,
		Thinking: cloneThinkingConfig(thread.Thinking),
	})
}

func (s *Server) handleBranchThread(w http.ResponseWriter, r *http.Request) {
	ts, ok := s.threadStore()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "thread store not configured"})
		return
	}
	var req BranchThreadRequest
	if r.Body != nil {
		if err := json.NewDecoder(s.limitedBody(w, r)).Decode(&req); err != nil && err != io.EOF {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
			return
		}
	}
	thread, err := ts.BranchThread(r.Context(), r.PathValue("key"), req.EntryID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, thread)
}

func (s *Server) handleListStates(w http.ResponseWriter, r *http.Request) {
	store := s.snapshotConfig().Store
	if store == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no store configured"})
		return
	}
	keys, err := store.List(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

func (s *Server) handleGetState(w http.ResponseWriter, r *http.Request) {
	store := s.snapshotConfig().Store
	if store == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no store configured"})
		return
	}
	key := r.PathValue("key")
	snap, err := store.Load(r.Context(), key)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleDeleteState(w http.ResponseWriter, r *http.Request) {
	store := s.snapshotConfig().Store
	if store == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no store configured"})
		return
	}
	key := r.PathValue("key")
	if err := store.Delete(r.Context(), key); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- helpers ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (s *Server) acquireThread(ctx context.Context, threadID string) (func(), error) {
	if threadID == "" {
		return func() {}, nil
	}
	s.poolMu.Lock()
	gate := s.threadGates[threadID]
	if gate == nil {
		gate = &threadGate{ch: make(chan struct{}, 1)}
		s.threadGates[threadID] = gate
	}
	gate.refs++
	s.poolMu.Unlock()

	select {
	case gate.ch <- struct{}{}:
		return func() {
			<-gate.ch
			s.poolMu.Lock()
			gate.refs--
			if gate.refs == 0 && s.threadGates[threadID] == gate {
				delete(s.threadGates, threadID)
			}
			s.poolMu.Unlock()
		}, nil
	case <-ctx.Done():
		s.poolMu.Lock()
		gate.refs--
		if gate.refs == 0 && s.threadGates[threadID] == gate {
			delete(s.threadGates, threadID)
		}
		s.poolMu.Unlock()
		return nil, ctx.Err()
	}
}

func (s *Server) loadAgent(ctx context.Context, threadID string, callCfg *agentcore.CallConfig) (*agentcore.Agent, *pooledAgent, error) {
	if threadID != "" && callCfg == nil {
		s.poolMu.Lock()
		entry := s.agentPool[threadID]
		if entry != nil && !entry.inUse && !entry.retired && !s.poolClosed {
			entry.inUse = true
			s.poolMu.Unlock()
			if ts, ok := s.threadStore(); ok {
				if threadCfg, hasCfg, err := ts.GetThreadConfig(ctx, threadID); err == nil && hasCfg {
					entry.agent.ApplyCallConfig(threadCfg)
				}
			}
			if err := entry.agent.LoadState(ctx, threadID); err == nil {
				return entry.agent, entry, nil
			}
			s.poolMu.Lock()
			entry.inUse = false
			entry.retired = true
			if s.agentPool[threadID] == entry {
				delete(s.agentPool, threadID)
			}
			s.poolMu.Unlock()
			entry.agent.Close()
		} else {
			s.poolMu.Unlock()
		}
	}

	cfg := s.snapshotConfig()
	var provider agentcore.ThreadConfigProvider
	if ts, ok := s.threadStore(); ok {
		provider = ts
	}
	agent, err := agentcore.LoadAgent(ctx, cfg, agentcore.LoadAgentOptions{
		ThreadID:          threadID,
		CallCfg:           callCfg,
		ThreadCfgProvider: provider,
	})
	if err != nil {
		return nil, nil, err
	}
	return agent, nil, nil
}

func (s *Server) releaseAgent(agent *agentcore.Agent, entry *pooledAgent, threadID string) {
	if agent == nil {
		return
	}
	if entry != nil {
		s.poolMu.Lock()
		entry.inUse = false
		shouldClose := entry.retired || s.poolClosed || threadID == ""
		if shouldClose && s.agentPool[threadID] == entry {
			delete(s.agentPool, threadID)
		}
		s.poolMu.Unlock()
		if shouldClose {
			agent.Close()
		}
		return
	}
	if threadID == "" {
		agent.Close()
		return
	}
	var toClose *agentcore.Agent
	s.poolMu.Lock()
	if s.poolClosed {
		s.poolMu.Unlock()
		agent.Close()
		return
	}
	if prev := s.agentPool[threadID]; prev != nil {
		if prev.inUse {
			// Never close or overwrite an entry currently checked out by another caller.
			s.poolMu.Unlock()
			agent.Close()
			return
		}
		prev.retired = true
		toClose = prev.agent
		s.agentPool[threadID] = &pooledAgent{threadID: threadID, agent: agent}
		s.poolMu.Unlock()
		if toClose != nil {
			toClose.Close()
		}
		return
	}
	if len(s.agentPool) >= s.poolLimit {
		evicted := false
		for key, candidate := range s.agentPool {
			if candidate.inUse {
				continue
			}
			candidate.retired = true
			toClose = candidate.agent
			delete(s.agentPool, key)
			evicted = true
			break
		}
		if !evicted {
			// All pooled entries are actively in use; close this extra instance.
			s.poolMu.Unlock()
			agent.Close()
			return
		}
	}
	s.agentPool[threadID] = &pooledAgent{threadID: threadID, agent: agent}
	s.poolMu.Unlock()
	if toClose != nil {
		toClose.Close()
	}
}

func (s *Server) saveAgentState(ctx context.Context, agent *agentcore.Agent, threadID string) error {
	store := s.snapshotConfig().Store
	if threadID == "" || store == nil {
		return nil
	}
	return agent.SaveState(ctx, threadID)
}

func mergeThinkingConfig(base, override *agentcore.ThinkingConfig) *agentcore.ThinkingConfig {
	if override == nil {
		if base == nil {
			return nil
		}
		cp := *base
		return &cp
	}
	cp := *override
	return &cp
}

func requestCallConfig(req ChatRequest) *agentcore.CallConfig {
	if req.Model == "" && req.ResponseFormat == nil && req.Thinking == nil && len(req.Skills) == 0 {
		return nil
	}
	return &agentcore.CallConfig{
		Model:          req.Model,
		ResponseFormat: agentcore.CloneResponseFormat(req.ResponseFormat),
		Thinking:       agentcore.CloneThinkingConfig(req.Thinking),
		Skills:         agentcore.CloneStringSlice(req.Skills),
	}
}

func cloneThinkingConfig(cfg *agentcore.ThinkingConfig) *agentcore.ThinkingConfig {
	if cfg == nil {
		return nil
	}
	cp := *cfg
	return &cp
}

func (s *Server) skillSummaries() []SkillSummary {
	cfg := s.snapshotConfig()
	return skillSummariesFor(cfg.AvailableSkills, cfg.SelectedSkills)
}

func cloneSkillMetadata(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func cloneSkillDiagnostics(in []skill.Diagnostic) []skill.Diagnostic {
	if len(in) == 0 {
		return nil
	}
	out := make([]skill.Diagnostic, len(in))
	copy(out, in)
	return out
}

func cloneSkills(in []skill.Skill) []skill.Skill {
	if len(in) == 0 {
		return nil
	}
	out := make([]skill.Skill, 0, len(in))
	for _, item := range in {
		cp := item
		cp.AllowedTools = agentcore.CloneStringSlice(item.AllowedTools)
		cp.Metadata = cloneSkillMetadata(item.Metadata)
		out = append(out, cp)
	}
	return out
}

func (s *Server) ensureThreadID(ctx context.Context, threadID string) (string, error) {
	if threadID != "" {
		return threadID, nil
	}
	ts, ok := s.threadStore()
	if !ok {
		return "", nil
	}
	thread, err := ts.CreateThread(ctx)
	if err != nil {
		return "", err
	}
	return thread.Info.ID, nil
}

func (s *Server) threadStore() (threadStore, bool) {
	store := s.snapshotConfig().Store
	if store == nil {
		return nil, false
	}
	ts, ok := store.(threadStore)
	return ts, ok
}

func (s *Server) snapshotConfig() agentcore.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cfg := s.config
	cfg.SelectedSkills = agentcore.CloneStringSlice(cfg.SelectedSkills)
	cfg.SkillPaths = agentcore.CloneStringSlice(cfg.SkillPaths)
	cfg.AvailableSkills = cloneSkills(cfg.AvailableSkills)
	cfg.SkillDiagnostics = cloneSkillDiagnostics(cfg.SkillDiagnostics)
	return cfg
}

func (s *Server) authorizeSkillAPI(w http.ResponseWriter, r *http.Request, reload bool) bool {
	cfg := s.snapshotConfig()
	if (!reload && cfg.DisableSkillRegistryAPI) || (reload && cfg.DisableSkillReloadAPI) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "skill API disabled"})
		return false
	}
	token := strings.TrimSpace(cfg.SkillAPIAuthToken)
	if token == "" {
		s.mu.RLock()
		allowUnauth := s.allowUnauthSkillAPI
		s.mu.RUnlock()
		if allowUnauth {
			return true
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="skills"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "skill API authentication required"})
		return false
	}
	if r == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing authorization"})
		return false
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	expected := "Bearer " + token
	if subtle.ConstantTimeCompare([]byte(auth), []byte(expected)) == 1 {
		return true
	}
	w.Header().Set("WWW-Authenticate", `Bearer realm="skills"`)
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid authorization"})
	return false
}

func skillSummariesFor(skills []skill.Skill, selected []string) []SkillSummary {
	if len(skills) == 0 {
		return nil
	}
	selectedSet := make(map[string]bool, len(selected))
	for _, name := range selected {
		selectedSet[name] = true
	}
	out := make([]SkillSummary, 0, len(skills))
	for _, item := range skills {
		out = append(out, SkillSummary{
			Name:                   item.Name,
			Description:            item.Description,
			FilePath:               item.FilePath,
			BaseDir:                item.BaseDir,
			DisableModelInvocation: item.DisableModelInvocation,
			Metadata:               cloneSkillMetadata(item.Metadata),
			SelectedByDefault:      selectedSet[item.Name],
		})
	}
	return out
}

func (s *Server) threadCallConfig(ctx context.Context, threadID string) (*agentcore.CallConfig, bool, error) {
	ts, ok := s.threadStore()
	if !ok {
		return nil, false, nil
	}
	cfg, hasCfg, err := ts.GetThreadConfig(ctx, threadID)
	if err != nil {
		return nil, false, err
	}
	return cfg, hasCfg, nil
}

func effectiveSkillSelection(defaultSkills []string, threadCfg *agentcore.CallConfig) []string {
	base := &agentcore.CallConfig{Skills: agentcore.CloneStringSlice(defaultSkills)}
	merged := agentcore.MergeCallConfig(base, threadCfg)
	if merged == nil {
		return nil
	}
	return agentcore.CloneStringSlice(merged.Skills)
}

func skillSnapshotEventPayload(cfg agentcore.Config) SkillsSnapshotStreamEvent {
	skills := skillSummariesFor(cfg.AvailableSkills, cfg.SelectedSkills)
	var visible, hidden int
	for _, item := range skills {
		if item.DisableModelInvocation {
			hidden++
		} else {
			visible++
		}
	}
	return SkillsSnapshotStreamEvent{
		Schema:    streamSchemaSkillsSnapshot,
		Type:      "skills_snapshot",
		Timestamp: time.Now(),
		Payload: SkillRegistryStatusResponse{
			Skills:                  skills,
			SelectedSkills:          agentcore.CloneStringSlice(cfg.SelectedSkills),
			EffectiveSelectedSkills: agentcore.CloneStringSlice(cfg.SelectedSkills),
			SkillPaths:              agentcore.CloneStringSlice(cfg.SkillPaths),
			Reloadable:              len(cfg.SkillPaths) > 0,
			Diagnostics:             cloneSkillDiagnostics(cfg.SkillDiagnostics),
			TotalSkills:             len(skills),
			VisibleSkills:           visible,
			HiddenSkills:            hidden,
			DiagnosticsCount:        len(cfg.SkillDiagnostics),
		},
	}
}

func diffSkillSummaries(oldSkills, newSkills []SkillSummary) (added, removed, updated []string) {
	oldByName := make(map[string]SkillSummary, len(oldSkills))
	newByName := make(map[string]SkillSummary, len(newSkills))
	for _, item := range oldSkills {
		oldByName[item.Name] = item
	}
	for _, item := range newSkills {
		newByName[item.Name] = item
	}
	for name, newItem := range newByName {
		oldItem, ok := oldByName[name]
		if !ok {
			added = append(added, name)
			continue
		}
		if !skillSummaryEqual(oldItem, newItem) {
			updated = append(updated, name)
		}
	}
	for name := range oldByName {
		if _, ok := newByName[name]; !ok {
			removed = append(removed, name)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	sort.Strings(updated)
	return added, removed, updated
}

func diffSkillDiagnostics(oldDiagnostics, newDiagnostics []skill.Diagnostic) (added, removed []skill.Diagnostic) {
	oldByKey := make(map[string]skill.Diagnostic, len(oldDiagnostics))
	newByKey := make(map[string]skill.Diagnostic, len(newDiagnostics))
	for _, item := range oldDiagnostics {
		oldByKey[item.Path+"\x00"+item.Message] = item
	}
	for _, item := range newDiagnostics {
		newByKey[item.Path+"\x00"+item.Message] = item
	}
	for key, item := range newByKey {
		if _, ok := oldByKey[key]; !ok {
			added = append(added, item)
		}
	}
	for key, item := range oldByKey {
		if _, ok := newByKey[key]; !ok {
			removed = append(removed, item)
		}
	}
	sort.Slice(added, func(i, j int) bool {
		if added[i].Path == added[j].Path {
			return added[i].Message < added[j].Message
		}
		return added[i].Path < added[j].Path
	})
	sort.Slice(removed, func(i, j int) bool {
		if removed[i].Path == removed[j].Path {
			return removed[i].Message < removed[j].Message
		}
		return removed[i].Path < removed[j].Path
	})
	return added, removed
}

func skillSummaryEqual(a, b SkillSummary) bool {
	if a.Name != b.Name ||
		a.Description != b.Description ||
		a.FilePath != b.FilePath ||
		a.BaseDir != b.BaseDir ||
		a.DisableModelInvocation != b.DisableModelInvocation {
		return false
	}
	if len(a.Metadata) != len(b.Metadata) {
		return false
	}
	for key, value := range a.Metadata {
		if b.Metadata[key] != value {
			return false
		}
	}
	return true
}

func withCORS(next http.Handler, cfg CORSConfig) http.Handler {
	origins := cfg.AllowOrigins
	if len(origins) == 0 {
		origins = []string{"*"}
	}
	methods := cfg.AllowMethods
	if len(methods) == 0 {
		methods = []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"}
	}
	headers := cfg.AllowHeaders
	if len(headers) == 0 {
		headers = []string{"Content-Type", "Authorization"}
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		allowWildcard := len(origins) == 1 && origins[0] == "*" && !cfg.AllowCredentials
		originAllowed := false
		if allowWildcard {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			originAllowed = true
		} else if origin != "" {
			// A bare "*" entry never grants access when credentials are enabled.
			for _, allowed := range origins {
				if allowed == origin || (allowed == "*" && !cfg.AllowCredentials) {
					w.Header().Set("Access-Control-Allow-Origin", origin)
					w.Header().Set("Vary", "Origin")
					originAllowed = true
					break
				}
			}
		}
		if originAllowed {
			w.Header().Set("Access-Control-Allow-Methods", strings.Join(methods, ", "))
			w.Header().Set("Access-Control-Allow-Headers", strings.Join(headers, ", "))
			if cfg.AllowCredentials && !allowWildcard && origin != "" {
				w.Header().Set("Access-Control-Allow-Credentials", "true")
			}
		}
		if r.Method == http.MethodOptions {
			if origin != "" && !originAllowed {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// SSEKeepAlive sends periodic comment lines to prevent proxy/browser timeouts.
// Call this in a goroutine and cancel the context when the stream ends.
func SSEKeepAlive(ctx context.Context, w http.ResponseWriter, interval time.Duration) {
	var mu sync.Mutex
	SSEKeepAliveLocked(ctx, w, &mu, interval)
}

// SSEKeepAliveLocked sends periodic SSE keepalive comments while synchronizing
// writes and flushes with mu, exiting immediately on write error.
func SSEKeepAliveLocked(ctx context.Context, w http.ResponseWriter, mu sync.Locker, interval time.Duration) {
	if interval <= 0 {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if mu != nil {
				mu.Lock()
			}
			_, err := fmt.Fprintf(w, ": keepalive\n\n")
			if err == nil {
				flusher.Flush()
			}
			if mu != nil {
				mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}
}
