package graph

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

// Checkpoint captures the complete execution state at a specific point.
type Checkpoint struct {
	ID        string          `json:"id"`
	GraphID   string          `json:"graph_id,omitempty"`
	NodeName  string          `json:"node_name"`
	StepIndex int64           `json:"step_index"`
	State     json.RawMessage `json:"state"`
	Metadata  map[string]any  `json:"metadata,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
}

// CheckpointStore persists and retrieves checkpoints.
type CheckpointStore interface {
	Save(ctx context.Context, cp Checkpoint) error
	Load(ctx context.Context, id string) (*Checkpoint, error)
	List(ctx context.Context, graphID string) ([]Checkpoint, error)
	Delete(ctx context.Context, id string) error
}

var ErrInterrupt = fmt.Errorf("execution interrupted")

// InterruptConfig configures interrupt behavior for a node.
type InterruptConfig struct {
	Before bool
	After  bool
}

var checkpointSeq atomic.Uint64

// InterruptableGraph wraps a CompiledGraph with checkpoint and interrupt support.
type InterruptableGraph struct {
	graph      *CompiledGraph
	store      CheckpointStore
	mu         sync.RWMutex
	interrupts map[string]InterruptConfig
}

func NewInterruptableGraph(cg *CompiledGraph, store CheckpointStore) *InterruptableGraph {
	return &InterruptableGraph{
		graph:      cg,
		store:      store,
		interrupts: make(map[string]InterruptConfig),
	}
}

func (ig *InterruptableGraph) SetInterrupt(nodeName string, cfg InterruptConfig) {
	ig.mu.Lock()
	defer ig.mu.Unlock()
	ig.interrupts[nodeName] = cfg
}

func (ig *InterruptableGraph) getInterrupt(nodeName string) (InterruptConfig, bool) {
	ig.mu.RLock()
	defer ig.mu.RUnlock()
	cfg, ok := ig.interrupts[nodeName]
	return cfg, ok
}

// InterruptResult is returned when execution is paused.
type InterruptResult struct {
	CheckpointID string
	NodeName     string
	Phase        string
	Output       string
}

func (ig *InterruptableGraph) Run(ctx context.Context, input string) (string, *InterruptResult, error) {
	rs := &interruptRunState{
		outputs:        make(map[string]string),
		reachable:      map[string]bool{ig.graph.Entry: true},
		completed:      make(map[string]bool),
		activatedEdges: make(map[string]map[string]bool),
	}
	return ig.runFrom(ctx, input, 0, nil, rs)
}

func (ig *InterruptableGraph) Resume(ctx context.Context, checkpointID string, input string) (string, *InterruptResult, error) {
	cp, err := ig.store.Load(ctx, checkpointID)
	if err != nil {
		return "", nil, fmt.Errorf("checkpoint load failed: %w", err)
	}

	var saved checkpointState
	if err := json.Unmarshal(cp.State, &saved); err != nil {
		return "", nil, fmt.Errorf("checkpoint decode failed: %w", err)
	}

	rs := &interruptRunState{
		outputs:        saved.Outputs,
		reachable:      saved.Reachable,
		completed:      saved.Completed,
		activatedEdges: saved.ActivatedEdges,
	}
	if rs.outputs == nil {
		rs.outputs = make(map[string]string)
	}
	if rs.reachable == nil {
		rs.reachable = make(map[string]bool)
		for name := range rs.outputs {
			rs.reachable[name] = true
		}
		rs.reachable[ig.graph.Entry] = true
	}
	if rs.completed == nil {
		rs.completed = make(map[string]bool)
		for name, out := range rs.outputs {
			if out != "" {
				rs.completed[name] = true
			}
		}
	}
	if rs.activatedEdges == nil {
		rs.activatedEdges = make(map[string]map[string]bool)
		// Legacy checkpoints without ActivatedEdges: treat static edges from completed nodes as active.
		for name := range rs.completed {
			if _, isCond := ig.graph.graph.conditionalEdges[name]; !isCond {
				for _, target := range ig.graph.graph.edges[name] {
					markActivatedEdge(rs.reachable, rs.activatedEdges, name, target)
				}
			}
		}
	}

	resumeInput := input
	if resumeInput == "" {
		resumeInput = saved.LastInput
	}

	return ig.runFrom(ctx, resumeInput, cp.StepIndex, cp, rs)
}

type checkpointState struct {
	Outputs        map[string]string          `json:"outputs"`
	Reachable      map[string]bool            `json:"reachable,omitempty"`
	Completed      map[string]bool            `json:"completed,omitempty"`
	ActivatedEdges map[string]map[string]bool `json:"activated_edges,omitempty"`
	LastInput      string                     `json:"last_input"`
}

type interruptRunState struct {
	outputs        map[string]string
	reachable      map[string]bool
	completed      map[string]bool
	activatedEdges map[string]map[string]bool
}

func (ig *InterruptableGraph) runFrom(ctx context.Context, input string, startLayer int64, resumeCP *Checkpoint, rs *interruptRunState) (string, *InterruptResult, error) {
	ctx, span, _ := agentcore.StartComponentRun(ctx, ig.graph.Tracer, "graph", ig.graph.Entry)
	defer span.End()
	if ig.graph.StateFn != nil {
		state := ig.graph.StateFn(ctx)
		if state != nil {
			ctx = WithGraphState(ctx, state)
		}
	}

	var steps int64
	skipResumeBeforeNode := ""
	if resumeCP != nil {
		if phase, _ := resumeCP.Metadata["phase"].(string); phase == "before" {
			skipResumeBeforeNode = resumeCP.NodeName
		}
	}

	for layerIdx := startLayer; layerIdx < int64(len(ig.graph.Sorted)); layerIdx++ {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		layer := ig.graph.Sorted[layerIdx]

		var layerNodes []string
		for _, name := range layer {
			if rs.reachable[name] && !rs.completed[name] {
				layerNodes = append(layerNodes, name)
			}
		}
		if len(layerNodes) == 0 {
			continue
		}
		sort.Strings(layerNodes)

		for _, name := range layerNodes {
			if err := ctx.Err(); err != nil {
				return "", nil, err
			}
			steps++
			if steps > ig.graph.MaxSteps {
				return "", nil, agentcore.WrapNodeError(agentcore.ErrExceedMaxSteps, "interruptable_graph")
			}

			intCfg, hasInterrupt := ig.getInterrupt(name)

			if hasInterrupt && intCfg.Before {
				if skipResumeBeforeNode == name {
					skipResumeBeforeNode = ""
				} else {
					ir, err := ig.saveCheckpoint(ctx, name, "before", input, layerIdx, rs)
					if err != nil {
						return "", nil, err
					}
					return "", ir, nil
				}
			}

			nodeInput := ig.resolveNodeInput(name, input, rs)

			step := ig.graph.getNode(name)
			nodeCtx, nodeSpan, _ := agentcore.StartComponentRun(ctx, ig.graph.Tracer, "graph_node", name)
			out, err := step.Run(nodeCtx, nodeInput)
			if err != nil {
				nodeSpan.RecordError(err)
				nodeSpan.End()
				return "", nil, agentcore.WrapNodeError(err, "interruptable_graph:"+name)
			}
			nodeSpan.End()

			rs.outputs[name] = out
			rs.completed[name] = true
			if err := ig.graph.graph.activateSuccessors(ctx, name, out, rs.reachable, rs.activatedEdges); err != nil {
				return "", nil, err
			}

			if hasInterrupt && intCfg.After {
				ir, err := ig.saveCheckpoint(ctx, name, "after", input, layerIdx, rs)
				if err != nil {
					return "", nil, err
				}
				ir.Output = out
				return "", ir, nil
			}
		}
	}

	result := FindTerminalOutput(allNodes(ig.graph.graph.nodes, ig.graph.StreamNodes), ig.graph.graph.edges, rs.outputs)
	return result, nil, nil
}

func (ig *InterruptableGraph) resolveNodeInput(name, graphInput string, rs *interruptRunState) string {
	preds := ig.graph.RevEdges[name]
	if len(preds) == 0 {
		return graphInput
	}
	var parts []string
	for _, p := range preds {
		if rs.completed[p] && rs.activatedEdges[p][name] {
			if out, ok := rs.outputs[p]; ok {
				parts = append(parts, out)
			}
		}
	}
	if len(parts) == 0 {
		return graphInput
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return JoinOutputs(parts)
}

func (ig *InterruptableGraph) saveCheckpoint(ctx context.Context, nodeName, phase, input string, layerIdx int64, rs *interruptRunState) (*InterruptResult, error) {
	state := checkpointState{
		Outputs:        rs.outputs,
		Reachable:      rs.reachable,
		Completed:      rs.completed,
		ActivatedEdges: rs.activatedEdges,
		LastInput:      input,
	}

	stateBytes, err := json.Marshal(state)
	if err != nil {
		return nil, fmt.Errorf("checkpoint encode failed: %w", err)
	}

	seq := checkpointSeq.Add(1)
	cpID := fmt.Sprintf("cp_%s_%s_%d_%d", nodeName, phase, time.Now().UnixNano(), seq)
	cp := Checkpoint{
		ID:        cpID,
		NodeName:  nodeName,
		StepIndex: layerIdx,
		State:     stateBytes,
		Metadata:  map[string]any{"phase": phase},
		CreatedAt: time.Now(),
	}

	if err := ig.store.Save(ctx, cp); err != nil {
		return nil, fmt.Errorf("checkpoint save failed: %w", err)
	}

	return &InterruptResult{
		CheckpointID: cpID,
		NodeName:     nodeName,
		Phase:        phase,
	}, nil
}

// --- In-memory checkpoint store ---

type MemoryCheckpointStore struct {
	mu          sync.RWMutex
	checkpoints map[string]Checkpoint
}

func NewMemoryCheckpointStore() *MemoryCheckpointStore {
	return &MemoryCheckpointStore{checkpoints: make(map[string]Checkpoint)}
}

func (s *MemoryCheckpointStore) Save(_ context.Context, cp Checkpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkpoints[cp.ID] = cp
	return nil
}

func (s *MemoryCheckpointStore) Load(_ context.Context, id string) (*Checkpoint, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp, ok := s.checkpoints[id]
	if !ok {
		return nil, fmt.Errorf("checkpoint %q not found", id)
	}
	return &cp, nil
}

func (s *MemoryCheckpointStore) List(_ context.Context, graphID string) ([]Checkpoint, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]Checkpoint, 0, len(s.checkpoints))
	for _, cp := range s.checkpoints {
		if graphID != "" && cp.GraphID != graphID {
			continue
		}
		result = append(result, cp)
	}
	return result, nil
}

func (s *MemoryCheckpointStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.checkpoints, id)
	return nil
}
