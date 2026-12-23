package util

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
)

// DefaultMaxLineBytes limits a single SSE line to 8 MiB.
const DefaultMaxLineBytes = 8 << 20

// DefaultMaxEventBytes limits the accumulated data payload of one SSE event to 16 MiB.
const DefaultMaxEventBytes = 16 << 20

// Event represents a single parsed Server-Sent Event.
type Event struct {
	Event string
	Data  string
	ID    string
}

// Reader incrementally parses a WHATWG-compliant text/event-stream with
// bounded line/event sizes and explicit error propagation.
type Reader struct {
	br            *bufio.Reader
	maxLineBytes  int
	maxEventBytes int
	eventType     string
	id            string
	data          []string
	dataBytes     int
	hasData       bool
	eof           bool
}

// NewReader creates an SSE reader over r with optional max line/event limits.
// Passing 0 uses DefaultMaxLineBytes / DefaultMaxEventBytes.
func NewReader(r io.Reader, maxLineBytes, maxEventBytes int) *Reader {
	if maxLineBytes <= 0 {
		maxLineBytes = DefaultMaxLineBytes
	}
	if maxEventBytes <= 0 {
		maxEventBytes = DefaultMaxEventBytes
	}
	return &Reader{
		br:            bufio.NewReaderSize(r, 64*1024),
		maxLineBytes:  maxLineBytes,
		maxEventBytes: maxEventBytes,
	}
}

// Next returns the next SSE event. At clean end-of-stream it returns
// (Event{}, io.EOF). Read errors or oversized lines/events are returned
// explicitly instead of silently stopping.
func (r *Reader) Next() (Event, error) {
	if r.eof {
		return Event{}, io.EOF
	}
	for {
		line, err := r.readLine()
		if err != nil && !errors.Is(err, io.EOF) {
			return Event{}, err
		}
		atEOF := errors.Is(err, io.EOF)

		if line == "" {
			if r.hasData {
				return r.dispatch(), nil
			}
			// Blank line resets pending event type per SSE framing boundaries.
			r.eventType = ""
			if atEOF {
				r.eof = true
				return Event{}, io.EOF
			}
			continue
		}

		if strings.HasPrefix(line, ":") {
			if atEOF {
				r.eof = true
				if r.hasData {
					return r.dispatch(), nil
				}
				return Event{}, io.EOF
			}
			continue
		}

		field, value := line, ""
		if idx := strings.IndexByte(line, ':'); idx >= 0 {
			field = line[:idx]
			value = line[idx+1:]
			if strings.HasPrefix(value, " ") {
				value = value[1:]
			}
		}

		switch field {
		case "event":
			r.eventType = value
		case "data":
			add := len(value)
			if r.hasData {
				add++
			}
			if r.dataBytes+add > r.maxEventBytes {
				return Event{}, fmt.Errorf("sse event exceeds maximum size of %d bytes", r.maxEventBytes)
			}
			r.data = append(r.data, value)
			r.dataBytes += add
			r.hasData = true
		case "id":
			if !strings.ContainsRune(value, 0) {
				r.id = value
			}
		}

		if atEOF {
			r.eof = true
			if r.hasData {
				return r.dispatch(), nil
			}
			return Event{}, io.EOF
		}
	}
}

func (r *Reader) dispatch() Event {
	ev := Event{
		Event: r.eventType,
		Data:  strings.Join(r.data, "\n"),
		ID:    r.id,
	}
	r.eventType = ""
	r.data = r.data[:0]
	r.dataBytes = 0
	r.hasData = false
	return ev
}

func (r *Reader) readLine() (string, error) {
	var buf []byte
	for {
		frag, isPrefix, err := r.br.ReadLine()
		if len(frag) > 0 {
			if len(buf)+len(frag) > r.maxLineBytes {
				return "", fmt.Errorf("sse line exceeds maximum size of %d bytes", r.maxLineBytes)
			}
			buf = append(buf, frag...)
		}
		if err != nil {
			if len(buf) > 0 && errors.Is(err, io.EOF) {
				return string(bytes.TrimRight(buf, "\r")), io.EOF
			}
			return string(buf), err
		}
		if !isPrefix {
			return string(bytes.TrimRight(buf, "\r")), nil
		}
	}
}
