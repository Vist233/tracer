// Package trace is the workload file: when each request arrives, how long it is, which prefix it
// shares and who sends it. A trace holds no prompt text. The same spec and seed always give the
// same bytes, so two variants can be compared on exactly the same load.
package trace

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// Version of the file format.
const Version = 1

// Header is the first line of a trace file.
type Header struct {
	Version     int     `json:"version"`
	Name        string  `json:"name"`
	Source      string  `json:"source"`
	Seed        uint64  `json:"seed"`
	Rate        float64 `json:"rate"`         // offered requests per second
	DurationS   float64 `json:"duration_s"`   // arrivals happen in [0, DurationS)
	BlockTokens int     `json:"block_tokens"` // tokens per prefix block (0: no shared prefixes)
	Requests    int     `json:"requests"`
	Dropped     int     `json:"dropped"` // source requests left out (too long for the context limit)
}

// Request is one line after the header.
type Request struct {
	AtUS   int64   `json:"at_us"` // planned send time since the start, microseconds
	In     int     `json:"in"`    // prompt tokens
	Out    int     `json:"out"`   // output tokens
	Blocks []int64 `json:"blocks,omitempty"`
	Key    int     `json:"key"` // client key index
	IP     int     `json:"ip"`  // client IP index
}

// At is the planned send time.
func (r Request) At() time.Duration { return time.Duration(r.AtUS) * time.Microsecond }

// Trace is a whole workload.
type Trace struct {
	Header   Header
	Requests []Request
}

// Validate checks what the load generator relies on.
func (t *Trace) Validate() error {
	if t.Header.Version != Version {
		return fmt.Errorf("trace version %d, want %d", t.Header.Version, Version)
	}
	if t.Header.Requests != len(t.Requests) {
		return fmt.Errorf("trace header says %d requests, file has %d", t.Header.Requests, len(t.Requests))
	}
	last := int64(0)
	for i, r := range t.Requests {
		switch {
		case r.AtUS < last:
			return fmt.Errorf("request %d arrives before the previous one", i)
		case r.In < MinInput || r.Out < 1:
			return fmt.Errorf("request %d: input %d (minimum %d), output %d (minimum 1)", i, r.In, MinInput, r.Out)
		case len(r.Blocks) > 0 && t.Header.BlockTokens < 1:
			return fmt.Errorf("request %d has prefix blocks but the trace has no block size", i)
		case r.Key < 0 || r.IP < 0:
			return fmt.Errorf("request %d: negative key or IP index", i)
		}
		last = r.AtUS
	}
	return nil
}

// Write writes the trace as JSON lines.
func (t *Trace) Write(w io.Writer) error {
	bw := bufio.NewWriter(w)
	enc := json.NewEncoder(bw)
	if err := enc.Encode(t.Header); err != nil {
		return err
	}
	for i := range t.Requests {
		if err := enc.Encode(&t.Requests[i]); err != nil {
			return err
		}
	}
	return bw.Flush()
}

// Read reads and validates a trace.
func Read(r io.Reader) (*Trace, error) {
	dec := json.NewDecoder(bufio.NewReaderSize(r, 1<<20))
	var t Trace
	if err := dec.Decode(&t.Header); err != nil {
		return nil, fmt.Errorf("trace header: %w", err)
	}
	for {
		var q Request
		err := dec.Decode(&q)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("trace request %d: %w", len(t.Requests), err)
		}
		t.Requests = append(t.Requests, q)
	}
	return &t, t.Validate()
}
