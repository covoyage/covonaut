package graph

import (
	"context"
	"sync"
	"testing"
)

func TestNewMemoryCheckpointStore(t *testing.T) {
	store := NewMemoryCheckpointStore()
	if store == nil {
		t.Fatal("expected non-nil")
	}
}

func TestMemoryCheckpointStore_SaveAndLoad(t *testing.T) {
	store := NewMemoryCheckpointStore()
	ctx := context.Background()

	cp := Checkpoint{
		ID:      "cp1",
		GraphID: "g1",
	}
	if err := store.Save(ctx, cp); err != nil {
		t.Fatal(err)
	}

	loaded, err := store.Load(ctx, "cp1")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ID != "cp1" {
		t.Fatalf("id = %q", loaded.ID)
	}
	if loaded.GraphID != "g1" {
		t.Fatalf("graphID = %q", loaded.GraphID)
	}
}

func TestMemoryCheckpointStore_LoadNotFound(t *testing.T) {
	store := NewMemoryCheckpointStore()
	_, err := store.Load(context.Background(), "nonexistent")
	if err == nil {
		t.Fatal("expected not found error")
	}
}

func TestMemoryCheckpointStore_List(t *testing.T) {
	store := NewMemoryCheckpointStore()
	ctx := context.Background()

	store.Save(ctx, Checkpoint{ID: "cp1", GraphID: "g1"})
	store.Save(ctx, Checkpoint{ID: "cp2", GraphID: "g1"})

	list, err := store.List(ctx, "g1")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("list length = %d", len(list))
	}
}

func TestMemoryCheckpointStore_Delete(t *testing.T) {
	store := NewMemoryCheckpointStore()
	ctx := context.Background()

	store.Save(ctx, Checkpoint{ID: "cp1"})
	if err := store.Delete(ctx, "cp1"); err != nil {
		t.Fatal(err)
	}

	_, err := store.Load(ctx, "cp1")
	if err == nil {
		t.Fatal("expected not found after delete")
	}
}

func TestNewInterruptableGraph(t *testing.T) {
	g := NewGraph()
	g.AddNode("a", identityStep("a"))
	cg, _ := g.Compile(CompileOptions{EntryNode: "a"})
	store := NewMemoryCheckpointStore()

	ig := NewInterruptableGraph(cg, store)
	if ig == nil {
		t.Fatal("expected non-nil")
	}
}

func TestInterruptableGraph_SetInterrupt(t *testing.T) {
	g := NewGraph()
	g.AddNode("a", identityStep("a"))
	cg, _ := g.Compile(CompileOptions{EntryNode: "a"})
	store := NewMemoryCheckpointStore()

	ig := NewInterruptableGraph(cg, store)
	ig.SetInterrupt("a", InterruptConfig{Before: true})
	ig.SetInterrupt("a", InterruptConfig{After: true})

	// Override should work
	ig.SetInterrupt("a", InterruptConfig{Before: false, After: true})
}

func TestInterruptableGraph_Run_NoInterrupt(t *testing.T) {
	g := NewGraph()
	g.AddNode("a", constStep("a", "hello"))
	cg, _ := g.Compile(CompileOptions{EntryNode: "a"})
	store := NewMemoryCheckpointStore()

	ig := NewInterruptableGraph(cg, store)
	out, ir, err := ig.Run(context.Background(), "input")
	if err != nil {
		t.Fatal(err)
	}
	if ir != nil {
		t.Fatalf("expected nil interrupt, got %+v", ir)
	}
	if out != "hello" {
		t.Fatalf("output = %q", out)
	}
}

func TestInterruptableGraph_Run_BeforeInterrupt(t *testing.T) {
	g := NewGraph()
	g.AddNode("a", constStep("a", "hello"))
	cg, _ := g.Compile(CompileOptions{EntryNode: "a"})
	store := NewMemoryCheckpointStore()

	ig := NewInterruptableGraph(cg, store)
	ig.SetInterrupt("a", InterruptConfig{Before: true})

	_, ir, err := ig.Run(context.Background(), "input")
	if err != nil {
		t.Fatal(err)
	}
	if ir == nil {
		t.Fatal("expected interrupt result")
	}
	if ir.NodeName != "a" || ir.Phase != "before" {
		t.Fatalf("ir = %+v", ir)
	}
}

func TestInterruptableGraph_Run_AfterInterrupt(t *testing.T) {
	g := NewGraph()
	g.AddNode("a", constStep("a", "hello"))
	cg, _ := g.Compile(CompileOptions{EntryNode: "a"})
	store := NewMemoryCheckpointStore()

	ig := NewInterruptableGraph(cg, store)
	ig.SetInterrupt("a", InterruptConfig{After: true})

	_, ir, err := ig.Run(context.Background(), "input")
	if err != nil {
		t.Fatal(err)
	}
	if ir == nil {
		t.Fatal("expected interrupt result")
	}
	if ir.NodeName != "a" || ir.Phase != "after" {
		t.Fatalf("ir = %+v", ir)
	}
}

func TestInterruptableGraph_RunAndResume(t *testing.T) {
	g := NewGraph()
	g.AddNode("a", constStep("a", "hello"))
	g.AddNode("b", constStep("b", "world"))
	g.AddEdge("a", "b")
	cg, _ := g.Compile(CompileOptions{EntryNode: "a"})
	store := NewMemoryCheckpointStore()

	ig := NewInterruptableGraph(cg, store)
	ig.SetInterrupt("a", InterruptConfig{Before: true})

	_, ir, err := ig.Run(context.Background(), "input")
	if err != nil {
		t.Fatal(err)
	}

	// Resume after interrupt
	out, ir2, err := ig.Resume(context.Background(), ir.CheckpointID, "")
	if err != nil {
		t.Fatal(err)
	}
	if ir2 != nil {
		t.Fatalf("expected no more interrupts, got %+v", ir2)
	}
	if out != "world" {
		t.Fatalf("output = %q", out)
	}
}

func TestInterruptableGraph_Resume_InvalidCheckpoint(t *testing.T) {
	g := NewGraph()
	g.AddNode("a", constStep("a", "hello"))
	cg, _ := g.Compile(CompileOptions{EntryNode: "a"})
	store := NewMemoryCheckpointStore()

	ig := NewInterruptableGraph(cg, store)
	_, _, err := ig.Resume(context.Background(), "nonexistent", "")
	if err == nil {
		t.Fatal("expected error for invalid checkpoint")
	}
}

func TestInterruptableGraph_Run_NodeError(t *testing.T) {
	g := NewGraph()
	g.AddNode("a", errStep("a", "fail"))
	cg, _ := g.Compile(CompileOptions{EntryNode: "a"})
	store := NewMemoryCheckpointStore()

	ig := NewInterruptableGraph(cg, store)
	_, _, err := ig.Run(context.Background(), "input")
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestInterruptableGraph_SiblingInterruptsAndStateAndEmptyOutput(t *testing.T) {
	g := NewGraph()
	var mu sync.Mutex
	runs := map[string]int{}
	makeStep := func(name, out string) Step {
		return &testStep{name: name, fn: func(ctx context.Context, input string) (string, error) {
			if GetGraphState(ctx) == nil {
				t.Errorf("node %s expected GraphState in context", name)
			}
			mu.Lock()
			runs[name]++
			mu.Unlock()
			return out, nil
		}}
	}
	_ = g.AddNode("start", makeStep("start", ""))
	_ = g.AddNode("b", makeStep("b", "B"))
	_ = g.AddNode("c", makeStep("c", "C"))
	_ = g.AddEdge("start", "b")
	_ = g.AddEdge("start", "c")
	cg, err := g.Compile(CompileOptions{
		EntryNode: "start",
		StateFn:   func(_ context.Context) *GraphState { return NewGraphState() },
	})
	if err != nil {
		t.Fatal(err)
	}
	ig := NewInterruptableGraph(cg, NewMemoryCheckpointStore())
	ig.SetInterrupt("b", InterruptConfig{After: true})

	_, ir, err := ig.Run(context.Background(), "initial")
	if err != nil {
		t.Fatal(err)
	}
	if ir == nil || ir.NodeName != "b" || ir.Phase != "after" {
		t.Fatalf("unexpected interrupt: %+v", ir)
	}
	out, ir2, err := ig.Resume(context.Background(), ir.CheckpointID, "")
	if err != nil {
		t.Fatal(err)
	}
	if ir2 != nil {
		t.Fatalf("unexpected second interrupt: %+v", ir2)
	}
	if out != "B\n---\nC" {
		t.Fatalf("out = %q, want B\\n---\\nC", out)
	}
	if runs["start"] != 1 || runs["b"] != 1 || runs["c"] != 1 {
		t.Fatalf("unexpected run counts: %#v", runs)
	}
}

func TestInterruptableGraph_BeforeInterruptDoesNotRerunSibling(t *testing.T) {
	g := NewGraph()
	runs := map[string]int{}
	makeStep := func(name, out string) Step {
		return &testStep{name: name, fn: func(_ context.Context, _ string) (string, error) {
			runs[name]++
			return out, nil
		}}
	}
	_ = g.AddNode("start", makeStep("start", "S"))
	_ = g.AddNode("a", makeStep("a", "A"))
	_ = g.AddNode("b", makeStep("b", "B"))
	_ = g.AddEdge("start", "a")
	_ = g.AddEdge("start", "b")
	cg, _ := g.Compile(CompileOptions{EntryNode: "start"})
	ig := NewInterruptableGraph(cg, NewMemoryCheckpointStore())
	ig.SetInterrupt("b", InterruptConfig{Before: true})

	_, ir, err := ig.Run(context.Background(), "in")
	if err != nil {
		t.Fatal(err)
	}
	if ir == nil || ir.NodeName != "b" || ir.Phase != "before" {
		t.Fatalf("unexpected interrupt: %+v", ir)
	}
	out, _, err := ig.Resume(context.Background(), ir.CheckpointID, "")
	if err != nil {
		t.Fatal(err)
	}
	if out != "A\n---\nB" {
		t.Fatalf("out = %q", out)
	}
	if runs["start"] != 1 || runs["a"] != 1 || runs["b"] != 1 {
		t.Fatalf("expected each node once, got %#v", runs)
	}
}

func TestInterruptableGraph_ConcurrentRuns(t *testing.T) {
	g := NewGraph()
	_ = g.AddNode("a", identityStep("a"))
	cg, _ := g.Compile(CompileOptions{EntryNode: "a"})
	ig := NewInterruptableGraph(cg, NewMemoryCheckpointStore())
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(v string) {
			defer wg.Done()
			out, _, err := ig.Run(context.Background(), v)
			if err != nil || out != v {
				t.Errorf("got (%q, %v), want %q", out, err, v)
			}
		}(string(rune('a' + i)))
	}
	wg.Wait()
}
