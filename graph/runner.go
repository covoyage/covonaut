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

var runnerRunSeq atomic.Uint64

// RunMode controls how the unified graph runner executes.
type RunMode string

const (
	RunModeDAG   RunMode = "dag"
	RunModePregl RunMode = "pregel"
)

// NodeTriggerMode controls when a node fires.
type NodeTriggerMode string

const (
	// TriggerAllPredecessors waits for ALL predecessors (DAG default).
	TriggerAllPredecessors NodeTriggerMode = "all"
	// TriggerAnyPredecessor fires when ANY predecessor completes (Pregel default).
	TriggerAnyPredecessor NodeTriggerMode = "any"
)

// RunnerConfig configures the unified graph runner.
type RunnerConfig struct {
	Mode     RunMode         // dag or pregel
	Trigger  NodeTriggerMode // all or any
	MaxSteps int64
	Store    CheckpointStore // optional: enable checkpointing
	StateFn  GenStateFn      // optional: per-run GraphState generator
	Tracer   agentcore.Tracer
}

// Runner is the unified execution engine for both DAG and Pregel graphs.
// It replaces the separate CompiledGraph.Run() and CompiledPregelGraph.Run()
// with a single execution model.
type Runner struct {
	nodes                    map[string]Step
	streamNodes              map[string]agentcore.StreamStep
	edges                    map[string][]string
	conditionals             map[string]conditionalEdge
	pregelConditionals       map[string]PregelEdgeRouter
	pregelConditionalTargets map[string][]string
	pregelNodes              map[string]PregelNode
	pregelStateMu            sync.Mutex
	pregelState              *PregelState
	revEdges                 map[string][]string
	entry                    string
	config                   RunnerConfig
	sorted                   [][]string // only for DAG mode
	stateFn                  GenStateFn
}

// NewDAGRunner creates a runner from a CompiledGraph.
func NewDAGRunner(cg *CompiledGraph, opts ...RunnerConfig) *Runner {
	cfg := RunnerConfig{Mode: RunModeDAG, Trigger: TriggerAllPredecessors, MaxSteps: cg.MaxSteps, Tracer: cg.Tracer}
	stateFn := cg.StateFn
	if len(opts) > 0 {
		cfg = opts[0]
		cfg.Mode = RunModeDAG
		if cfg.Trigger == "" {
			cfg.Trigger = TriggerAllPredecessors
		}
		if cfg.MaxSteps <= 0 {
			cfg.MaxSteps = cg.MaxSteps
		}
		if cfg.StateFn != nil {
			stateFn = cfg.StateFn
		}
		if cfg.Tracer == nil {
			cfg.Tracer = cg.Tracer
		}
	}

	revEdges := make(map[string][]string)
	for k, v := range cg.RevEdges {
		revEdges[k] = v
	}

	streamNodes := make(map[string]agentcore.StreamStep, len(cg.StreamNodes))
	for k, v := range cg.StreamNodes {
		streamNodes[k] = v
	}

	return &Runner{
		nodes:        cg.graph.nodes,
		streamNodes:  streamNodes,
		edges:        cg.graph.edges,
		conditionals: cg.graph.conditionalEdges,
		revEdges:     revEdges,
		entry:        cg.Entry,
		config:       cfg,
		sorted:       cg.Sorted,
		stateFn:      stateFn,
	}
}

// NewPregelRunner creates a runner from a CompiledPregelGraph. Each superstep
// gives active nodes independent clones of one shared snapshot, then merges
// their outputs deterministically after all nodes finish.
func NewPregelRunner(cpg *CompiledPregelGraph, state *PregelState, opts ...RunnerConfig) *Runner {
	cfg := RunnerConfig{Mode: RunModePregl, Trigger: TriggerAnyPredecessor, MaxSteps: cpg.maxSteps}
	if len(opts) > 0 {
		cfg = opts[0]
		cfg.Mode = RunModePregl
		if cfg.Trigger == "" {
			cfg.Trigger = TriggerAnyPredecessor
		}
		if cfg.MaxSteps <= 0 {
			cfg.MaxSteps = cpg.maxSteps
		}
	}
	if state == nil {
		internalState := PregelState{}
		state = &internalState
	} else if *state == nil {
		*state = PregelState{}
	}

	revEdges := make(map[string][]string)
	for from, tos := range cpg.pg.edges {
		for _, to := range tos {
			if to != PregelEnd {
				revEdges[to] = append(revEdges[to], from)
			}
		}
	}

	return &Runner{
		edges:                    cpg.pg.edges,
		revEdges:                 revEdges,
		entry:                    cpg.entry,
		config:                   cfg,
		pregelConditionals:       cpg.pg.conditionalEdges,
		pregelConditionalTargets: cpg.pg.conditionalTargets,
		pregelNodes:              cpg.pg.nodes,
		pregelState:              state,
	}
}

// Run executes the graph using the configured mode.
func (r *Runner) Run(ctx context.Context, input string) (string, error) {
	ctx, span, _ := agentcore.StartComponentRun(ctx, r.config.Tracer, "graph", r.entry)
	defer span.End()
	switch r.config.Mode {
	case RunModeDAG:
		return r.runDAG(ctx, input)
	case RunModePregl:
		return r.runPregelStyle(ctx, input)
	default:
		return r.runDAG(ctx, input)
	}
}

// RunStream executes the graph in streaming mode. Each node receives a
// *StreamReader[string] as input and produces one as output. Nodes that only
// implement Step are automatically adapted (input stream collected → Run →
// result wrapped as single-element stream). The final output is returned as a
// stream so the caller can consume chunks progressively.
type streamEdge struct {
	from string
	to   string
}

func (r *Runner) RunStream(ctx context.Context, input string) (*agentcore.StreamReader[string], error) {
	if r.config.Mode != RunModeDAG {
		return nil, fmt.Errorf("streaming mode only supports RunModeDAG")
	}
	if len(r.conditionals) > 0 {
		return nil, fmt.Errorf("streaming mode does not support output-based conditional edges")
	}
	ctx, span, _ := agentcore.StartComponentRun(ctx, r.config.Tracer, "graph", r.entry)
	runCtx, runCancel := context.WithCancel(ctx)
	endWithErr := func(err error) (*agentcore.StreamReader[string], error) {
		runCancel()
		span.RecordError(err)
		span.End()
		return nil, err
	}
	if r.stateFn != nil {
		state := r.stateFn(runCtx)
		if state != nil {
			runCtx = WithGraphState(runCtx, state)
		}
	}

	inputStream := agentcore.NewStreamFromValue(input)
	streams := map[string]*agentcore.StreamReader[string]{}
	edgeStreams := map[streamEdge][]*agentcore.StreamReader[string]{}
	reachable := map[string]bool{r.entry: true}
	var allStreams []*agentcore.StreamReader[string]
	trackStream := func(s *agentcore.StreamReader[string]) {
		if s != nil {
			allStreams = append(allStreams, s)
		}
	}
	cancelAllStreams := func() {
		for _, s := range allStreams {
			s.Cancel()
		}
	}
	trackStream(inputStream)

	var steps int64
	for _, layer := range r.sorted {
		if err := runCtx.Err(); err != nil {
			cancelAllStreams()
			return endWithErr(err)
		}
		var layerNodes []string
		for _, name := range layer {
			if reachable[name] {
				layerNodes = append(layerNodes, name)
			}
		}
		if len(layerNodes) == 0 {
			continue
		}
		sort.Strings(layerNodes)

		if steps+int64(len(layerNodes)) > r.config.MaxSteps {
			cancelAllStreams()
			return endWithErr(agentcore.WrapNodeError(agentcore.ErrExceedMaxSteps, "runner:dag:stream"))
		}

		type streamResult struct {
			name   string
			stream *agentcore.StreamReader[string]
		}
		resultCh := make(chan streamResult, len(layerNodes))
		errCh := make(chan error, len(layerNodes))
		var wg sync.WaitGroup

		for _, name := range layerNodes {
			steps++
			inStream := r.resolveInputStream(name, inputStream, edgeStreams)
			streamStep := r.nodeAsStreamStep(name)

			wg.Add(1)
			go func(nodeName string, ss agentcore.StreamStep, in *agentcore.StreamReader[string]) {
				defer wg.Done()
				nodeCtx, nodeSpan, _ := agentcore.StartComponentRun(runCtx, r.config.Tracer, "graph_node", nodeName)
				defer nodeSpan.End()
				out, err := ss.RunStream(nodeCtx, in)
				if err != nil {
					nodeSpan.RecordError(err)
					runCancel()
					errCh <- agentcore.WrapNodeError(err, "runner:dag:stream:"+nodeName)
					return
				}
				if out == nil {
					nodeErr := agentcore.NewNodeError("stream step returned nil stream", nil, "runner:dag:stream", nodeName)
					nodeSpan.RecordError(nodeErr)
					runCancel()
					errCh <- nodeErr
					return
				}
				resultCh <- streamResult{name: nodeName, stream: out}
			}(name, streamStep, inStream)
		}

		wg.Wait()
		close(resultCh)
		close(errCh)

		var results []streamResult
		for res := range resultCh {
			trackStream(res.stream)
			results = append(results, res)
		}
		if err, ok := <-errCh; ok {
			cancelAllStreams()
			return endWithErr(err)
		}

		for _, res := range results {
			streams[res.name] = res.stream
			targets := r.edges[res.name]
			if len(targets) == 0 {
				continue
			}
			copies := fanOutStream(res.stream, len(targets))
			for i, to := range targets {
				trackStream(copies[i])
				key := streamEdge{from: res.name, to: to}
				edgeStreams[key] = append(edgeStreams[key], copies[i])
				reachable[to] = true
			}
		}
	}

	terminalStream := r.mergeTerminalStreams(streams)
	out := agentcore.NewStreamReader[string](16)
	pipeDone := make(chan struct{})
	go func() {
		defer close(pipeDone)
		defer runCancel()
		defer span.End()
		defer out.Close()
		for {
			val, ok := terminalStream.Recv()
			if !ok {
				break
			}
			if !out.Send(val) {
				terminalStream.Cancel()
				cancelAllStreams()
				return
			}
		}
		if err := terminalStream.Err(); err != nil {
			span.RecordError(err)
			out.SetError(err)
		}
	}()
	go func() {
		select {
		case <-out.Done():
			terminalStream.Cancel()
			cancelAllStreams()
		case <-pipeDone:
		}
	}()
	return out, nil
}

func fanOutStream(src *agentcore.StreamReader[string], n int) []*agentcore.StreamReader[string] {
	if n <= 1 {
		return []*agentcore.StreamReader[string]{src}
	}
	outs := make([]*agentcore.StreamReader[string], n)
	for i := range outs {
		outs[i] = agentcore.NewStreamReader[string](16)
	}
	go func() {
		defer func() {
			err := src.Err()
			for _, out := range outs {
				if err != nil {
					out.SetError(err)
				} else {
					out.Close()
				}
			}
		}()
		alive := make([]bool, n)
		remaining := n
		for i := range alive {
			alive[i] = true
		}
		for {
			val, ok := src.Recv()
			if !ok {
				return
			}
			for i, out := range outs {
				if !alive[i] {
					continue
				}
				if !out.Send(val) {
					alive[i] = false
					remaining--
				}
			}
			if remaining == 0 {
				src.Cancel()
				return
			}
		}
	}()
	return outs
}

// nodeAsStreamStep returns the node as a StreamStep. StreamStep nodes are
// used directly; Step nodes are auto-wrapped via AsStreamStep.
func (r *Runner) nodeAsStreamStep(name string) agentcore.StreamStep {
	if ss, ok := r.streamNodes[name]; ok {
		return ss
	}
	return agentcore.AsStreamStep(r.nodes[name])
}

func (r *Runner) resolveInputStream(name string, graphInput *agentcore.StreamReader[string], edgeStreams map[streamEdge][]*agentcore.StreamReader[string]) *agentcore.StreamReader[string] {
	preds := r.revEdges[name]
	if len(preds) == 0 {
		return graphInput
	}
	var predStreams []*agentcore.StreamReader[string]
	for _, p := range preds {
		key := streamEdge{from: p, to: name}
		if list := edgeStreams[key]; len(list) > 0 {
			predStreams = append(predStreams, list[0])
			edgeStreams[key] = list[1:]
		}
	}
	if len(predStreams) == 0 {
		return agentcore.NewStreamFromValue("")
	}
	if len(predStreams) == 1 {
		return predStreams[0]
	}
	return agentcore.Merge(predStreams...)
}

func (r *Runner) mergeTerminalStreams(streams map[string]*agentcore.StreamReader[string]) *agentcore.StreamReader[string] {
	nodes := allNodes(r.nodes, r.streamNodes)
	var names []string
	for name := range nodes {
		if edges, hasEdges := r.edges[name]; !hasEdges || len(edges) == 0 {
			if _, ok := streams[name]; ok {
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)
	terminalStreams := make([]*agentcore.StreamReader[string], 0, len(names))
	for _, name := range names {
		terminalStreams = append(terminalStreams, streams[name])
	}
	if len(terminalStreams) == 0 {
		return agentcore.NewStreamFromValue("")
	}
	if len(terminalStreams) == 1 {
		return terminalStreams[0]
	}
	return agentcore.Merge(terminalStreams...)
}

func (r *Runner) runDAG(ctx context.Context, input string) (string, error) {
	if r.stateFn != nil {
		state := r.stateFn(ctx)
		if state != nil {
			ctx = WithGraphState(ctx, state)
		}
	}
	outputs := make(map[string]string)
	completed := make(map[string]bool)
	reachable := map[string]bool{r.entry: true}
	activatedEdges := make(map[string]map[string]bool)

	var steps int64
	for _, layer := range r.sorted {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		var layerNodes []string
		for _, name := range layer {
			if reachable[name] {
				layerNodes = append(layerNodes, name)
			}
		}
		if len(layerNodes) == 0 {
			continue
		}
		sort.Strings(layerNodes)

		if steps+int64(len(layerNodes)) > r.config.MaxSteps {
			return "", agentcore.WrapNodeError(agentcore.ErrExceedMaxSteps, "runner:dag")
		}

		layerCtx, cancel := context.WithCancel(ctx)
		results := make(map[string]string, len(layerNodes))
		errs := make(map[string]error, len(layerNodes))
		var mu sync.Mutex
		var wg sync.WaitGroup

		for _, name := range layerNodes {
			steps++
			nodeInput := r.resolveInput(name, input, outputs, completed, activatedEdges)

			wg.Add(1)
			go func(nodeName, nodeIn string) {
				defer wg.Done()
				nodeCtx, span, _ := agentcore.StartComponentRun(layerCtx, r.config.Tracer, "graph_node", nodeName)
				defer span.End()
				out, err := r.runnerGetNode(nodeName).Run(nodeCtx, nodeIn)
				if err != nil {
					span.RecordError(err)
					cancel()
				}
				mu.Lock()
				results[nodeName] = out
				errs[nodeName] = err
				mu.Unlock()
			}(name, nodeInput)
		}

		wg.Wait()
		cancel()

		for _, name := range layerNodes {
			if err := errs[name]; err != nil {
				return "", agentcore.WrapNodeError(err, "runner:dag:"+name)
			}
		}
		for _, name := range layerNodes {
			out := results[name]
			outputs[name] = out
			completed[name] = true
			if conditional, ok := r.conditionals[name]; ok {
				target := conditional.route(ctx, out)
				matched := false
				for _, candidate := range conditional.targets {
					if candidate == target {
						markActivatedEdge(reachable, activatedEdges, name, target)
						matched = true
						break
					}
				}
				if !matched {
					return "", agentcore.NewNodeError("conditional edge: no matching target", nil, "runner:dag", name, target)
				}
				continue
			}
			for _, target := range r.edges[name] {
				markActivatedEdge(reachable, activatedEdges, name, target)
			}
		}
	}

	return FindTerminalOutput(allNodes(r.nodes, r.streamNodes), r.edges, outputs), nil
}

// runnerGetNode resolves a node name to a Step. StreamStep nodes are auto-adapted
// via StreamStepToStep for the non-streaming execution path.
func (r *Runner) runnerGetNode(name string) Step {
	if step, ok := r.nodes[name]; ok {
		return step
	}
	if ss, ok := r.streamNodes[name]; ok {
		return agentcore.StreamStepToStep(ss)
	}
	return nil
}

func (r *Runner) runPregelStyle(ctx context.Context, input string) (string, error) {
	if r.stateFn != nil {
		state := r.stateFn(ctx)
		if state != nil {
			ctx = WithGraphState(ctx, state)
		}
	}

	r.pregelStateMu.Lock()
	runState := r.pregelState.Clone()
	r.pregelStateMu.Unlock()
	if runState == nil {
		runState = PregelState{}
	}
	if input != "" {
		runState["input"] = input
	}

	runID := runnerRunSeq.Add(1)
	active := []string{r.entry}
	var steps int64

	commitState := func() {
		r.pregelStateMu.Lock()
		*r.pregelState = runState.Clone()
		r.pregelStateMu.Unlock()
	}

	for len(active) > 0 {
		if err := ctx.Err(); err != nil {
			commitState()
			return "", err
		}
		steps++
		if steps > r.config.MaxSteps {
			commitState()
			return "", agentcore.WrapNodeError(agentcore.ErrExceedMaxSteps, "runner:pregel")
		}

		sort.Strings(active)
		if r.config.Store != nil {
			if err := r.saveStepCheckpoint(ctx, runID, active, steps, runState); err != nil {
				commitState()
				return "", fmt.Errorf("runner pregel checkpoint save failed: %w", err)
			}
		}

		for _, name := range active {
			if _, ok := r.pregelNodes[name]; !ok {
				commitState()
				return "", agentcore.NewNodeError("node not found", nil, "runner:pregel", name)
			}
		}

		var nextActive []string
		nextSet := make(map[string]bool)

		baseState := runState.Clone()
		stepCtx, cancel := context.WithCancel(ctx)
		results := make(map[string]PregelState, len(active))
		errs := make(map[string]error, len(active))
		var mu sync.Mutex
		var wg sync.WaitGroup

		for _, name := range active {
			node := r.pregelNodes[name]
			wg.Add(1)
			go func(nodeName string, nodeFn PregelNode) {
				defer wg.Done()
				nodeCtx, span, _ := agentcore.StartComponentRun(stepCtx, r.config.Tracer, "graph_node", nodeName)
				output, err := nodeFn(nodeCtx, baseState.Clone())
				if err != nil {
					span.RecordError(err)
					cancel()
				}
				span.End()
				mu.Lock()
				results[nodeName] = output
				errs[nodeName] = err
				mu.Unlock()
			}(name, node)
		}

		wg.Wait()
		cancel()

		for _, name := range active {
			if err := errs[name]; err != nil {
				commitState()
				return "", agentcore.WrapNodeError(err, "runner:pregel:"+name)
			}
		}
		for _, name := range active {
			for key, value := range results[name] {
				runState[key] = value
			}
		}

		hitEnd := false
		routeState := runState.Clone()
		for _, name := range active {
			if targets, ok := r.edges[name]; ok {
				for _, t := range targets {
					if t == PregelEnd {
						hitEnd = true
						continue
					}
					if !nextSet[t] {
						nextSet[t] = true
						nextActive = append(nextActive, t)
					}
				}
			}
			if router, ok := r.pregelConditionals[name]; ok {
				for _, target := range router(ctx, routeState.Clone()) {
					if err := r.validatePregelTarget(name, target); err != nil {
						commitState()
						return "", err
					}
					if target == PregelEnd {
						hitEnd = true
						continue
					}
					if !nextSet[target] {
						nextSet[target] = true
						nextActive = append(nextActive, target)
					}
				}
			}
		}

		if hitEnd {
			commitState()
			return "done", nil
		}

		active = nextActive
	}

	commitState()
	return "done", nil
}

func (r *Runner) validatePregelTarget(source, target string) error {
	declared := r.pregelConditionalTargets[source]
	if len(declared) > 0 {
		for _, candidate := range declared {
			if candidate == target {
				return nil
			}
		}
		return agentcore.NewNodeError("conditional edge returned undeclared target", nil, "runner:pregel", source, target)
	}
	if target == PregelEnd {
		return nil
	}
	if _, ok := r.pregelNodes[target]; !ok {
		return agentcore.NewNodeError("conditional edge returned unknown target", nil, "runner:pregel", source, target)
	}
	return nil
}

func (r *Runner) resolveInput(name, graphInput string, outputs map[string]string, completed map[string]bool, activatedEdges map[string]map[string]bool) string {
	preds := r.revEdges[name]
	if len(preds) == 0 {
		return graphInput
	}
	var parts []string
	for _, p := range preds {
		if completed[p] && activatedEdges[p][name] {
			parts = append(parts, outputs[p])
		}
	}
	if len(parts) == 1 {
		return parts[0]
	}
	if len(parts) > 1 {
		return JoinOutputs(parts)
	}
	return graphInput
}

func (r *Runner) saveStepCheckpoint(ctx context.Context, runID uint64, active []string, step int64, state PregelState) error {
	stateBytes, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	cp := Checkpoint{
		ID:        fmt.Sprintf("runner_%s_run_%d_step_%d", r.entry, runID, step),
		GraphID:   fmt.Sprintf("runner_%s_run_%d", r.entry, runID),
		NodeName:  active[0],
		StepIndex: step,
		State:     stateBytes,
		Metadata:  map[string]any{"active_nodes": append([]string(nil), active...), "mode": string(r.config.Mode)},
		CreatedAt: time.Now(),
	}
	return r.config.Store.Save(ctx, cp)
}
