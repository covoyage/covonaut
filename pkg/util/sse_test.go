package util

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestReaderSpecCompliance(t *testing.T) {
	input := ": keepalive\n" +
		"event:message\n" +
		"data:line1\n" +
		"data: line2\n" +
		"\n" +
		"event: stale\n" +
		"\n" +
		"data:{}\n" +
		"\n" +
		"event: final\n" +
		"data: tail"

	r := NewReader(strings.NewReader(input), 0, 0)
	ev1, err := r.Next()
	if err != nil || ev1.Event != "message" || ev1.Data != "line1\nline2" {
		t.Fatalf("ev1 = %+v, err = %v", ev1, err)
	}
	ev2, err := r.Next()
	if err != nil || ev2.Event != "" || ev2.Data != "{}" {
		t.Fatalf("ev2 = %+v, err = %v", ev2, err)
	}
	ev3, err := r.Next()
	if err != nil || ev3.Event != "final" || ev3.Data != "tail" {
		t.Fatalf("ev3 = %+v, err = %v", ev3, err)
	}
	if _, err := r.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}
}

func TestReaderLargeLineAndLimit(t *testing.T) {
	big := strings.Repeat("a", 128*1024)
	r := NewReader(strings.NewReader("data: "+big+"\n\n"), 0, 0)
	ev, err := r.Next()
	if err != nil || ev.Data != big {
		t.Fatalf("large line failed: len=%d err=%v", len(ev.Data), err)
	}

	limited := NewReader(strings.NewReader("data: "+strings.Repeat("b", 1024)+"\n\n"), 128, 128)
	if _, err := limited.Next(); err == nil {
		t.Fatal("expected oversized line error")
	}
}
