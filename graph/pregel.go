package graph

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

// PregelState is the shared mutable state passed between Pregel nodes.
type PregelState map[string]any

func (s PregelState) Clone() PregelState {
	if s == nil {
		return nil
	}
	visited := make(map[visitKey]reflect.Value)
	cp := make(PregelState, len(s))
	rv := reflect.ValueOf(s)
	visited[visitKey{ptr: rv.Pointer(), typ: rv.Type()}] = reflect.ValueOf(cp)
	for k, v := range s {
		cp[k] = deepCopyValueVisited(v, visited)
	}
	return cp
}

type visitKey struct {
	ptr uintptr
	typ reflect.Type
	len int
}

// deepCopyValue recursively deep-copies a value that may contain nested slices
// and maps (the typical shape of PregelState values). It avoids the silent data
// loss of JSON round-tripping (e.g. channels, functions, int64 → float64).
func deepCopyValue(v any) any {
	if v == nil {
		return nil
	}
	return deepCopyValueVisited(v, make(map[visitKey]reflect.Value))
}

func deepCopyValueVisited(v any, visited map[visitKey]reflect.Value) any {
	if v == nil {
		return nil
	}
	switch val := v.(type) {
	case map[string]any:
		if val == nil {
			return val
		}
		key := visitKey{ptr: reflect.ValueOf(val).Pointer(), typ: reflect.TypeOf(val)}
		if existing, ok := visited[key]; ok {
			return existing.Interface()
		}
		cp := make(map[string]any, len(val))
		visited[key] = reflect.ValueOf(cp)
		for k, elem := range val {
			cp[k] = deepCopyValueVisited(elem, visited)
		}
		return cp
	case []any:
		if val == nil {
			return val
		}
		var key visitKey
		if len(val) > 0 || cap(val) > 0 {
			key = visitKey{ptr: reflect.ValueOf(val).Pointer(), typ: reflect.TypeOf(val), len: len(val)}
			if existing, ok := visited[key]; ok {
				return existing.Interface()
			}
		}
		cp := make([]any, len(val))
		if len(val) > 0 || cap(val) > 0 {
			visited[key] = reflect.ValueOf(cp)
		}
		for i, elem := range val {
			cp[i] = deepCopyValueVisited(elem, visited)
		}
		return cp
	case []agentcore.Message:
		if val == nil {
			return val
		}
		cp := make([]agentcore.Message, len(val))
		for i, m := range val {
			cp[i] = m.Clone()
		}
		return cp
	}

	rv := reflect.ValueOf(v)
	cp := deepCopyReflect(rv, visited)
	if !cp.IsValid() {
		return nil
	}
	return cp.Interface()
}

func deepCopyReflect(rv reflect.Value, visited map[visitKey]reflect.Value) reflect.Value {
	if !rv.IsValid() {
		return rv
	}
	switch rv.Kind() {
	case reflect.Interface:
		if rv.IsNil() {
			return reflect.Zero(rv.Type())
		}
		elem := deepCopyReflect(rv.Elem(), visited)
		out := reflect.New(rv.Type()).Elem()
		if elem.IsValid() {
			out.Set(elem)
		}
		return out
	case reflect.Map:
		if rv.IsNil() {
			return rv
		}
		key := visitKey{ptr: rv.Pointer(), typ: rv.Type()}
		if existing, ok := visited[key]; ok {
			return existing
		}
		cp := reflect.MakeMapWithSize(rv.Type(), rv.Len())
		visited[key] = cp
		iter := rv.MapRange()
		for iter.Next() {
			k := deepCopyReflect(iter.Key(), visited)
			val := iter.Value()
			var valCopy reflect.Value
			if val.Kind() == reflect.Interface && val.IsNil() {
				valCopy = reflect.Zero(rv.Type().Elem())
			} else if (val.Kind() == reflect.Ptr || val.Kind() == reflect.Map || val.Kind() == reflect.Slice || val.Kind() == reflect.Func || val.Kind() == reflect.Chan) && val.IsNil() {
				valCopy = reflect.Zero(rv.Type().Elem())
			} else {
				elem := deepCopyValueVisited(val.Interface(), visited)
				if elem == nil {
					valCopy = reflect.Zero(rv.Type().Elem())
				} else {
					valCopy = reflect.ValueOf(elem)
				}
			}
			cp.SetMapIndex(k, valCopy)
		}
		return cp
	case reflect.Slice:
		if rv.IsNil() {
			return rv
		}
		var key visitKey
		if rv.Len() > 0 || rv.Cap() > 0 {
			key = visitKey{ptr: rv.Pointer(), typ: rv.Type(), len: rv.Len()}
			if existing, ok := visited[key]; ok {
				return existing
			}
		}
		cp := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Cap())
		if rv.Len() > 0 || rv.Cap() > 0 {
			visited[key] = cp
		}
		for i := 0; i < rv.Len(); i++ {
			elemVal := rv.Index(i)
			if elemVal.Kind() == reflect.Interface && elemVal.IsNil() {
				cp.Index(i).Set(reflect.Zero(rv.Type().Elem()))
				continue
			}
			if (elemVal.Kind() == reflect.Ptr || elemVal.Kind() == reflect.Map || elemVal.Kind() == reflect.Slice || elemVal.Kind() == reflect.Func || elemVal.Kind() == reflect.Chan) && elemVal.IsNil() {
				cp.Index(i).Set(reflect.Zero(rv.Type().Elem()))
				continue
			}
			elem := deepCopyValueVisited(elemVal.Interface(), visited)
			if elem == nil {
				cp.Index(i).Set(reflect.Zero(rv.Type().Elem()))
			} else {
				cp.Index(i).Set(reflect.ValueOf(elem))
			}
		}
		return cp
	case reflect.Array:
		cp := reflect.New(rv.Type()).Elem()
		for i := 0; i < rv.Len(); i++ {
			cp.Index(i).Set(deepCopyReflect(rv.Index(i), visited))
		}
		return cp
	case reflect.Ptr:
		if rv.IsNil() {
			return rv
		}
		key := visitKey{ptr: rv.Pointer(), typ: rv.Type()}
		if existing, ok := visited[key]; ok {
			return existing
		}
		elemType := rv.Type().Elem()
		if !shouldDeepCopyType(elemType) {
			return rv
		}
		cp := reflect.New(elemType)
		visited[key] = cp
		cp.Elem().Set(deepCopyReflect(rv.Elem(), visited))
		return cp
	case reflect.Struct:
		if !structHasMutableExportedFields(rv.Type()) {
			return rv
		}
		cp := reflect.New(rv.Type()).Elem()
		cp.Set(rv)
		for i := 0; i < rv.NumField(); i++ {
			field := cp.Field(i)
			if !field.CanSet() {
				continue
			}
			field.Set(deepCopyReflect(rv.Field(i), visited))
		}
		return cp
	default:
		return rv
	}
}

func shouldDeepCopyType(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Map, reflect.Slice, reflect.Interface, reflect.Ptr, reflect.Array:
		return true
	case reflect.Struct:
		return structHasMutableExportedFields(t)
	default:
		return false
	}
}

func structHasMutableExportedFields(t reflect.Type) bool {
	seen := make(map[reflect.Type]bool)
	var check func(reflect.Type) bool
	check = func(cur reflect.Type) bool {
		if seen[cur] {
			return false
		}
		seen[cur] = true
		switch cur.Kind() {
		case reflect.Map, reflect.Slice, reflect.Interface, reflect.Ptr:
			return true
		case reflect.Array:
			return check(cur.Elem())
		case reflect.Struct:
			if cur == reflect.TypeOf(time.Time{}) {
				return false
			}
			for i := 0; i < cur.NumField(); i++ {
				f := cur.Field(i)
				if !f.IsExported() {
					continue
				}
				if check(f.Type) {
					return true
				}
			}
		}
		return false
	}
	return check(t)
}

func (s PregelState) GetString(key string) string {
	v, _ := s[key].(string)
	return v
}

func (s PregelState) GetMessages(key string) []agentcore.Message {
	raw, ok := s[key]
	if !ok {
		return nil
	}
	if msgs, ok := raw.([]agentcore.Message); ok {
		return msgs
	}
	return nil
}

const PregelEnd = "__end__"

type PregelNode func(ctx context.Context, state PregelState) (PregelState, error)

type PregelEdgeRouter func(ctx context.Context, state PregelState) []string

type PregelGraph struct {
	nodes              map[string]PregelNode
	edges              map[string][]string
	conditionalEdges   map[string]PregelEdgeRouter
	conditionalTargets map[string][]string
}

func NewPregelGraph() *PregelGraph {
	return &PregelGraph{
		nodes:              make(map[string]PregelNode),
		edges:              make(map[string][]string),
		conditionalEdges:   make(map[string]PregelEdgeRouter),
		conditionalTargets: make(map[string][]string),
	}
}

func (pg *PregelGraph) AddNode(name string, node PregelNode) error {
	if name == PregelEnd {
		return fmt.Errorf("pregel: %q is a reserved name", PregelEnd)
	}
	if node == nil {
		return fmt.Errorf("pregel: node %q function is nil", name)
	}
	if _, exists := pg.nodes[name]; exists {
		return fmt.Errorf("pregel: duplicate node %q", name)
	}
	pg.nodes[name] = node
	return nil
}

func (pg *PregelGraph) AddEdge(from, to string) error {
	if _, ok := pg.nodes[from]; !ok {
		return fmt.Errorf("pregel: unknown source node %q", from)
	}
	if to != PregelEnd {
		if _, ok := pg.nodes[to]; !ok {
			return fmt.Errorf("pregel: unknown target node %q", to)
		}
	}
	pg.edges[from] = append(pg.edges[from], to)
	return nil
}

func (pg *PregelGraph) SetConditionalEdge(from string, router PregelEdgeRouter) error {
	return pg.SetConditionalEdgeWithTargets(from, nil, router)
}

// SetConditionalEdgeWithTargets registers a dynamic router and declares its
// possible targets for validation, introspection, and visualization.
func (pg *PregelGraph) SetConditionalEdgeWithTargets(from string, targets []string, router PregelEdgeRouter) error {
	if _, ok := pg.nodes[from]; !ok {
		return fmt.Errorf("pregel: unknown source node %q", from)
	}
	if router == nil {
		return fmt.Errorf("pregel: conditional router is required")
	}
	for _, target := range targets {
		if target == PregelEnd {
			continue
		}
		if _, ok := pg.nodes[target]; !ok {
			return fmt.Errorf("pregel: unknown conditional target node %q", target)
		}
	}
	pg.conditionalEdges[from] = router
	pg.conditionalTargets[from] = append([]string(nil), targets...)
	return nil
}

type CompiledPregelGraph struct {
	pg       *PregelGraph
	entry    string
	maxSteps int64
}

func (pg *PregelGraph) Compile(entryNode string, maxSteps ...int64) (*CompiledPregelGraph, error) {
	if _, ok := pg.nodes[entryNode]; !ok {
		return nil, fmt.Errorf("pregel: entry node %q not found", entryNode)
	}

	limit := int64(100)
	if len(maxSteps) > 0 && maxSteps[0] > 0 {
		limit = maxSteps[0]
	}

	snapshot := &PregelGraph{
		nodes:              make(map[string]PregelNode, len(pg.nodes)),
		edges:              make(map[string][]string, len(pg.edges)),
		conditionalEdges:   make(map[string]PregelEdgeRouter, len(pg.conditionalEdges)),
		conditionalTargets: make(map[string][]string, len(pg.conditionalTargets)),
	}
	for k, v := range pg.nodes {
		snapshot.nodes[k] = v
	}
	for k, v := range pg.edges {
		snapshot.edges[k] = append([]string(nil), v...)
	}
	for k, v := range pg.conditionalEdges {
		snapshot.conditionalEdges[k] = v
	}
	for k, v := range pg.conditionalTargets {
		snapshot.conditionalTargets[k] = append([]string(nil), v...)
	}

	return &CompiledPregelGraph{pg: snapshot, entry: entryNode, maxSteps: limit}, nil
}

func (cpg *CompiledPregelGraph) Run(ctx context.Context, initial PregelState) (PregelState, error) {
	state := initial.Clone()
	if state == nil {
		state = PregelState{}
	}
	active := []string{cpg.entry}
	var steps int64

	for len(active) > 0 {
		if err := ctx.Err(); err != nil {
			return state, err
		}
		steps++
		if steps > cpg.maxSteps {
			return state, agentcore.WrapNodeError(agentcore.ErrExceedMaxSteps, "pregel")
		}

		sort.Strings(active)
		for _, name := range active {
			if _, ok := cpg.pg.nodes[name]; !ok {
				return state, agentcore.NewNodeError("node not found", nil, "pregel", name)
			}
		}

		var nextActive []string
		nextSet := make(map[string]bool)

		stepSnapshot := state.Clone()
		results := make(map[string]PregelState, len(active))
		errs := make(map[string]error, len(active))
		var mu sync.Mutex
		var wg sync.WaitGroup

		for _, name := range active {
			node := cpg.pg.nodes[name]
			wg.Add(1)
			go func(nodeName string, nodeFn PregelNode) {
				defer wg.Done()
				out, err := nodeFn(ctx, stepSnapshot.Clone())
				mu.Lock()
				results[nodeName] = out
				errs[nodeName] = err
				mu.Unlock()
			}(name, node)
		}

		wg.Wait()

		for _, name := range active {
			if err := errs[name]; err != nil {
				return state, agentcore.WrapNodeError(err, "pregel:"+name)
			}
		}

		for _, name := range active {
			for k, v := range results[name] {
				state[k] = v
			}
		}

		hitEnd := false
		routeState := state.Clone()
		for _, name := range active {
			if staticTargets, ok := cpg.pg.edges[name]; ok {
				for _, t := range staticTargets {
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

			if router, ok := cpg.pg.conditionalEdges[name]; ok {
				targets := router(ctx, routeState.Clone())
				for _, t := range targets {
					if err := cpg.pg.validateConditionalTarget(name, t); err != nil {
						return state, err
					}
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
		}

		if hitEnd {
			return state, nil
		}

		active = nextActive
	}

	return state, nil
}

func (cpg *CompiledPregelGraph) RunString(ctx context.Context, input string) (string, error) {
	initial := PregelState{"input": input}
	final, err := cpg.Run(ctx, initial)
	if err != nil {
		return "", err
	}
	return final.GetString("output"), nil
}

// PregelCheckpointer adds checkpoint support to Pregel execution.
type PregelCheckpointer struct {
	graph *CompiledPregelGraph
	store CheckpointStore
}

func NewPregelCheckpointer(cpg *CompiledPregelGraph, store CheckpointStore) *PregelCheckpointer {
	return &PregelCheckpointer{graph: cpg, store: store}
}

func (pc *PregelCheckpointer) RunWithCheckpoints(ctx context.Context, initial PregelState, graphID string) (PregelState, error) {
	state := initial.Clone()
	if state == nil {
		state = PregelState{}
	}
	active := []string{pc.graph.entry}
	var steps int64

	for len(active) > 0 {
		if err := ctx.Err(); err != nil {
			return state, err
		}
		steps++
		if steps > pc.graph.maxSteps {
			return state, agentcore.WrapNodeError(agentcore.ErrExceedMaxSteps, "pregel_checkpointed")
		}

		sort.Strings(active)
		stateBytes, err := json.Marshal(state)
		if err != nil {
			return state, fmt.Errorf("pregel checkpoint marshal failed: %w", err)
		}
		cp := Checkpoint{
			ID:        fmt.Sprintf("pregel_%s_step_%d", graphID, steps),
			GraphID:   graphID,
			NodeName:  active[0],
			StepIndex: steps,
			State:     stateBytes,
			Metadata:  map[string]any{"active_nodes": append([]string(nil), active...)},
			CreatedAt: time.Now(),
		}
		if err := pc.store.Save(ctx, cp); err != nil {
			return state, fmt.Errorf("pregel checkpoint save failed: %w", err)
		}

		var nextActive []string
		nextSet := make(map[string]bool)

		stepSnapshot := state.Clone()
		results := make(map[string]PregelState, len(active))
		for _, name := range active {
			node, ok := pc.graph.pg.nodes[name]
			if !ok {
				return state, agentcore.NewNodeError("node not found", nil, "pregel_checkpointed", name)
			}
			out, err := node(ctx, stepSnapshot.Clone())
			if err != nil {
				return state, agentcore.WrapNodeError(err, "pregel_checkpointed:"+name)
			}
			results[name] = out
		}

		for _, name := range active {
			for k, v := range results[name] {
				state[k] = v
			}
		}

		hitEnd := false
		routeState := state.Clone()
		for _, name := range active {
			if targets, ok := pc.graph.pg.edges[name]; ok {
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
			if router, ok := pc.graph.pg.conditionalEdges[name]; ok {
				for _, t := range router(ctx, routeState.Clone()) {
					if err := pc.graph.pg.validateConditionalTarget(name, t); err != nil {
						return state, err
					}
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
		}

		if hitEnd {
			return state, nil
		}

		active = nextActive
	}

	return state, nil
}

func (pg *PregelGraph) validateConditionalTarget(source, target string) error {
	declared := pg.conditionalTargets[source]
	if len(declared) > 0 {
		for _, candidate := range declared {
			if candidate == target {
				return nil
			}
		}
		return agentcore.NewNodeError("conditional edge returned undeclared target", nil, "pregel", source, target)
	}
	if target == PregelEnd {
		return nil
	}
	if _, ok := pg.nodes[target]; !ok {
		return agentcore.NewNodeError("conditional edge returned unknown target", nil, "pregel", source, target)
	}
	return nil
}
