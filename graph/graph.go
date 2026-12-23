package graph

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/covoyage/covonaut/agentcore"
)

// Step is a unit of work in a graph node.
// Re-exported from the root package for convenience.
type Step = agentcore.Step

// Graph is a DAG-based execution engine. Nodes are named Steps connected
// by directed edges. The engine performs topological sorting at compile time
// and executes independent branches in parallel at runtime.
type Graph struct {
	nodes            map[string]Step
	streamNodes      map[string]agentcore.StreamStep
	edges            map[string][]string
	conditionalEdges map[string]conditionalEdge
}

type conditionalEdge struct {
	route   func(ctx context.Context, output string) string
	targets []string
}

func NewGraph() *Graph {
	return &Graph{
		nodes:            make(map[string]Step),
		streamNodes:      make(map[string]agentcore.StreamStep),
		edges:            make(map[string][]string),
		conditionalEdges: make(map[string]conditionalEdge),
	}
}

func (g *Graph) AddNode(name string, step Step) error {
	if step == nil {
		return fmt.Errorf("graph: node %q step is nil", name)
	}
	if g.nodeExists(name) {
		return fmt.Errorf("graph: duplicate node %q", name)
	}
	g.nodes[name] = step
	return nil
}

// AddStreamNode adds a streaming node. The node processes input as a stream
// and produces output as a stream. The graph engine uses StreamStep semantics
// when executing in streaming mode (Runner.RunStream).
func (g *Graph) AddStreamNode(name string, step agentcore.StreamStep) error {
	if step == nil {
		return fmt.Errorf("graph: stream node %q step is nil", name)
	}
	if g.nodeExists(name) {
		return fmt.Errorf("graph: duplicate node %q", name)
	}
	g.streamNodes[name] = step
	return nil
}

func (g *Graph) nodeExists(name string) bool {
	if _, ok := g.nodes[name]; ok {
		return true
	}
	if _, ok := g.streamNodes[name]; ok {
		return true
	}
	return false
}

func (g *Graph) AddEdge(from, to string) error {
	if !g.nodeExists(from) {
		return fmt.Errorf("graph: unknown source node %q", from)
	}
	if !g.nodeExists(to) {
		return fmt.Errorf("graph: unknown target node %q", to)
	}
	if _, conditional := g.conditionalEdges[from]; conditional {
		return fmt.Errorf("graph: node %q already has conditional outgoing edges", from)
	}
	g.edges[from] = append(g.edges[from], to)
	return nil
}

func (g *Graph) AddConditionalEdge(from string, route func(ctx context.Context, output string) string, targets []string) error {
	if !g.nodeExists(from) {
		return fmt.Errorf("graph: unknown source node %q", from)
	}
	for _, t := range targets {
		if !g.nodeExists(t) {
			return fmt.Errorf("graph: unknown target node %q", t)
		}
	}
	if route == nil {
		return fmt.Errorf("graph: conditional route is required")
	}
	if len(targets) == 0 {
		return fmt.Errorf("graph: conditional targets are required")
	}
	if len(g.edges[from]) > 0 {
		return fmt.Errorf("graph: node %q already has static outgoing edges", from)
	}
	if _, exists := g.conditionalEdges[from]; exists {
		return fmt.Errorf("graph: node %q already has conditional outgoing edges", from)
	}
	g.conditionalEdges[from] = conditionalEdge{route: route, targets: append([]string(nil), targets...)}
	g.edges[from] = append(g.edges[from], targets...)
	return nil
}

// CompileOptions configures graph compilation.
type CompileOptions struct {
	EntryNode string
	MaxSteps  int64
	Tracer    agentcore.Tracer
	// StateFn, if set, is called at the start of each Run to create a
	// GraphState that is shared across all nodes via context. Use
	// GetGraphState(ctx) inside node implementations to access it.
	// Nodes in the same layer execute concurrently; the state is
	// mutex-protected for safe concurrent reads and writes.
	StateFn GenStateFn
}

// CompiledGraph is a validated, ready-to-execute DAG.
type CompiledGraph struct {
	graph       *Graph
	Entry       string
	Sorted      [][]string
	MaxSteps    int64
	InDegree    map[string]int64
	RevEdges    map[string][]string
	StateFn     GenStateFn
	StreamNodes map[string]agentcore.StreamStep
	Tracer      agentcore.Tracer
}

func (g *Graph) Compile(opts CompileOptions) (*CompiledGraph, error) {
	if opts.EntryNode == "" {
		return nil, fmt.Errorf("graph: EntryNode is required")
	}
	if !g.nodeExists(opts.EntryNode) {
		return nil, fmt.Errorf("graph: entry node %q not found", opts.EntryNode)
	}

	maxSteps := opts.MaxSteps
	if maxSteps <= 0 {
		maxSteps = 100
	}

	inDegree := make(map[string]int64)
	revEdges := make(map[string][]string)

	allNames := make(map[string]struct{}, len(g.nodes)+len(g.streamNodes))
	for name := range g.nodes {
		allNames[name] = struct{}{}
		inDegree[name] = 0
	}
	for name := range g.streamNodes {
		allNames[name] = struct{}{}
		inDegree[name] = 0
	}
	for from, tos := range g.edges {
		for _, to := range tos {
			inDegree[to]++
			revEdges[to] = append(revEdges[to], from)
		}
	}

	sorted, err := topoSort(allNames, g.edges, inDegree)
	if err != nil {
		return nil, err
	}

	streamNodes := make(map[string]agentcore.StreamStep, len(g.streamNodes))
	for name, s := range g.streamNodes {
		streamNodes[name] = s
	}

	snapshot := &Graph{
		nodes:            make(map[string]Step, len(g.nodes)),
		streamNodes:      make(map[string]agentcore.StreamStep, len(g.streamNodes)),
		edges:            make(map[string][]string, len(g.edges)),
		conditionalEdges: make(map[string]conditionalEdge, len(g.conditionalEdges)),
	}
	for name, s := range g.nodes {
		snapshot.nodes[name] = s
	}
	for name, s := range g.streamNodes {
		snapshot.streamNodes[name] = s
	}
	for from, tos := range g.edges {
		snapshot.edges[from] = append([]string(nil), tos...)
	}
	for from, ce := range g.conditionalEdges {
		snapshot.conditionalEdges[from] = conditionalEdge{
			route:   ce.route,
			targets: append([]string(nil), ce.targets...),
		}
	}

	return &CompiledGraph{
		graph:       snapshot,
		Entry:       opts.EntryNode,
		Sorted:      sorted,
		MaxSteps:    maxSteps,
		InDegree:    inDegree,
		RevEdges:    revEdges,
		StateFn:     opts.StateFn,
		StreamNodes: streamNodes,
		Tracer:      opts.Tracer,
	}, nil
}

func topoSort(nodeNames map[string]struct{}, edges map[string][]string, inDegreeOrig map[string]int64) ([][]string, error) {
	inDegree := make(map[string]int64)
	for k, v := range inDegreeOrig {
		inDegree[k] = v
	}

	var layers [][]string
	remaining := int64(len(nodeNames))

	for remaining > 0 {
		var layer []string
		for name := range inDegree {
			if inDegree[name] == 0 {
				layer = append(layer, name)
			}
		}
		if len(layer) == 0 {
			return nil, fmt.Errorf("graph: cycle detected — cannot topologically sort")
		}
		layers = append(layers, layer)
		for _, name := range layer {
			delete(inDegree, name)
			remaining--
			for _, to := range edges[name] {
				inDegree[to]--
			}
		}
	}
	return layers, nil
}

// Run executes the compiled graph.
func (cg *CompiledGraph) Run(ctx context.Context, input string) (string, error) {
	ctx, span, _ := agentcore.StartComponentRun(ctx, cg.Tracer, "graph", cg.Entry)
	defer span.End()
	if cg.StateFn != nil {
		state := cg.StateFn(ctx)
		if state != nil {
			ctx = WithGraphState(ctx, state)
		}
	}
	outputs := make(map[string]string)
	completed := make(map[string]bool)
	reachable := map[string]bool{cg.Entry: true}
	activatedEdges := make(map[string]map[string]bool)

	var steps int64
	for _, layer := range cg.Sorted {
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

		if steps+int64(len(layerNodes)) > cg.MaxSteps {
			return "", agentcore.WrapNodeError(agentcore.ErrExceedMaxSteps, "graph")
		}

		layerCtx, cancel := context.WithCancel(ctx)
		results := make(map[string]string, len(layerNodes))
		errs := make(map[string]error, len(layerNodes))
		var mu sync.Mutex
		var wg sync.WaitGroup

		for _, name := range layerNodes {
			steps++
			nodeInput := input
			if preds, ok := cg.RevEdges[name]; ok && len(preds) > 0 {
				var parts []string
				for _, p := range preds {
					if completed[p] && activatedEdges[p][name] {
						parts = append(parts, outputs[p])
					}
				}
				if len(parts) == 1 {
					nodeInput = parts[0]
				} else if len(parts) > 1 {
					nodeInput = JoinOutputs(parts)
				}
			}

			wg.Add(1)
			go func(nodeName, nodeIn string) {
				defer wg.Done()
				nodeCtx, nodeSpan, _ := agentcore.StartComponentRun(layerCtx, cg.Tracer, "graph_node", nodeName)
				defer nodeSpan.End()
				step := cg.getNode(nodeName)
				out, err := step.Run(nodeCtx, nodeIn)
				if err != nil {
					nodeSpan.RecordError(err)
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
				return "", agentcore.WrapNodeError(err, "graph:"+name)
			}
		}
		for _, name := range layerNodes {
			out := results[name]
			outputs[name] = out
			completed[name] = true
			if err := cg.graph.activateSuccessors(ctx, name, out, reachable, activatedEdges); err != nil {
				return "", err
			}
		}
	}

	return FindTerminalOutput(allNodes(cg.graph.nodes, cg.StreamNodes), cg.graph.edges, outputs), nil
}

func (g *Graph) activateSuccessors(ctx context.Context, name, output string, reachable map[string]bool, activatedEdges map[string]map[string]bool) error {
	if conditional, ok := g.conditionalEdges[name]; ok {
		target := conditional.route(ctx, output)
		for _, candidate := range conditional.targets {
			if candidate == target {
				markActivatedEdge(reachable, activatedEdges, name, target)
				return nil
			}
		}
		return agentcore.NewNodeError("conditional edge: no matching target", nil, "conditional", name, target)
	}
	for _, target := range g.edges[name] {
		markActivatedEdge(reachable, activatedEdges, name, target)
	}
	return nil
}

func markActivatedEdge(reachable map[string]bool, activatedEdges map[string]map[string]bool, from, to string) {
	reachable[to] = true
	if activatedEdges[from] == nil {
		activatedEdges[from] = make(map[string]bool)
	}
	activatedEdges[from][to] = true
}

var _ Step = (*CompiledGraph)(nil)

// allNodes merges Step and StreamStep node names into a single map for use
// by FindTerminalOutput (which only needs the names, not the values).
func allNodes(stepNodes map[string]Step, streamNodes map[string]agentcore.StreamStep) map[string]Step {
	merged := make(map[string]Step, len(stepNodes)+len(streamNodes))
	for k, v := range stepNodes {
		merged[k] = v
	}
	for k := range streamNodes {
		merged[k] = nil // value unused, key presence is all that matters
	}
	return merged
}

// getNode returns the Step for a node name. StreamStep nodes are auto-adapted
// via StreamStepToStep so they work in the non-streaming execution path.
func (cg *CompiledGraph) getNode(name string) Step {
	if step, ok := cg.graph.nodes[name]; ok {
		return step
	}
	if ss, ok := cg.StreamNodes[name]; ok {
		return agentcore.StreamStepToStep(ss)
	}
	return nil
}

// FindTerminalOutput finds the output of terminal nodes (nodes with no outgoing edges).
func FindTerminalOutput(nodes map[string]Step, edges map[string][]string, outputs map[string]string) string {
	terminal := make(map[string]bool)
	for name := range nodes {
		if _, hasEdges := edges[name]; !hasEdges || len(edges[name]) == 0 {
			terminal[name] = true
		}
	}
	var names []string
	for name := range terminal {
		if out, ok := outputs[name]; ok && out != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var parts []string
	for _, name := range names {
		parts = append(parts, outputs[name])
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return JoinOutputs(parts)
}

// JoinOutputs merges multiple outputs with a separator.
func JoinOutputs(parts []string) string {
	result := ""
	for i, p := range parts {
		if i > 0 {
			result += "\n---\n"
		}
		result += p
	}
	return result
}
