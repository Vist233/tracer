package protocol

import (
	"bytes"
	"errors"
	"io"
)

// MaxEventBytes bounds one SSE event; a larger event means a broken or hostile upstream.
const MaxEventBytes = 1 << 20

// ErrEventTooLarge is returned when an event exceeds MaxEventBytes.
var ErrEventTooLarge = errors.New("sse: event larger than 1 MB")

// Event is one server-sent event. Raw and Data point into the reader's buffer and are valid only
// until the next call to Next.
type Event struct {
	Raw  []byte // the event exactly as received, including its terminating blank line
	Data []byte // the joined data: lines (one line: a slice of Raw, no copy)
	Done bool   // data is [DONE]
}

// SSEReader splits an upstream stream into events. It finds event boundaries only; it never
// decodes token chunks (classification is a separate, structural step: ClassifyChunk).
type SSEReader struct {
	r          io.Reader
	buf        []byte
	start, end int
	scratch    []byte
	eof        bool
	bomDone    bool
}

// NewSSEReader reads from r using buf (from a pool; grown up to MaxEventBytes if an event needs it).
func NewSSEReader(r io.Reader, buf []byte) *SSEReader {
	if len(buf) < 512 {
		buf = make([]byte, 4096)
	}
	return &SSEReader{r: r, buf: buf[:cap(buf)]}
}

// Next returns the next event. At the end of the stream it returns io.EOF; bytes after the last
// blank line (an upstream that ends with "data: [DONE]\n") are returned as a final event first.
func (s *SSEReader) Next() (Event, error) {
	for {
		if !s.bomDone && (s.end-s.start >= 3 || s.eof) {
			// The SSE standard: a UTF-8 byte-order mark at the start of the stream is ignored.
			if bytes.HasPrefix(s.buf[s.start:s.end], []byte("\xEF\xBB\xBF")) {
				s.start += 3
			}
			s.bomDone = true
		}
		if !s.bomDone {
			if err := s.fill(); err != nil {
				return Event{}, err
			}
			continue
		}
		if ev, n, ok := s.parse(s.eof); ok {
			s.start += n
			if ev.Raw != nil {
				return ev, nil
			}
			continue // a block with no data (comments only): skip it
		}
		if s.eof {
			return Event{}, io.EOF
		}
		if err := s.fill(); err != nil {
			return Event{}, err
		}
	}
}

func (s *SSEReader) fill() error {
	if s.start > 0 {
		s.end = copy(s.buf, s.buf[s.start:s.end])
		s.start = 0
	}
	if s.end == len(s.buf) {
		if len(s.buf) >= MaxEventBytes {
			return ErrEventTooLarge
		}
		nb := make([]byte, min(2*len(s.buf), MaxEventBytes))
		copy(nb, s.buf[:s.end])
		s.buf = nb
	}
	n, err := s.r.Read(s.buf[s.end:])
	s.end += n
	if err == io.EOF {
		s.eof = true
		return nil
	}
	if err != nil && n == 0 {
		return err
	}
	return nil
}

// parse looks for one complete event in buf[start:end]. It returns the event, the bytes it
// used, and ok. A block made only of comments or unknown fields returns ok with Raw == nil.
func (s *SSEReader) parse(atEOF bool) (ev Event, used int, ok bool) {
	w := s.buf[s.start:s.end]
	dataLines := 0
	var first []byte
	s.scratch = s.scratch[:0]
	i := 0
	for {
		j := bytes.IndexAny(w[i:], "\r\n")
		if j < 0 {
			if !atEOF || i == len(w) {
				if atEOF && i == len(w) && i > 0 {
					return s.finish(w, i, dataLines, first)
				}
				return Event{}, 0, false
			}
			j = len(w) - i // last line without a newline at EOF
		}
		line := w[i : i+j]
		next := i + j
		if next < len(w) {
			if w[next] == '\r' {
				if next+1 == len(w) && !atEOF {
					return Event{}, 0, false // maybe "\r\n" split across reads
				}
				next++
				if next < len(w) && w[next] == '\n' {
					next++
				}
			} else {
				next++
			}
		}
		if len(line) == 0 {
			if i == 0 {
				return Event{}, next, true // stray blank line between events
			}
			return s.finish(w, next, dataLines, first)
		}
		if v, isData := bytes.CutPrefix(line, []byte("data:")); isData {
			v = bytes.TrimPrefix(v, []byte(" "))
			if dataLines == 0 {
				first = v
			} else {
				if dataLines == 1 {
					s.scratch = append(s.scratch, first...)
				}
				s.scratch = append(append(s.scratch, '\n'), v...)
			}
			dataLines++
		}
		i = next
		if i >= len(w) {
			if atEOF {
				return s.finish(w, i, dataLines, first)
			}
			return Event{}, 0, false
		}
	}
}

func (s *SSEReader) finish(w []byte, used, dataLines int, first []byte) (Event, int, bool) {
	if dataLines == 0 {
		return Event{}, used, true
	}
	data := first
	if dataLines > 1 {
		data = s.scratch
	}
	return Event{Raw: w[:used], Data: data, Done: string(data) == "[DONE]"}, used, true
}

// StreamError writes an error as an SSE event (P1-5: once the stream has started, the status is
// already 200, so the error travels in the stream; the caller closes the stream afterwards and
// sends no [DONE]).
func StreamError(w io.Writer, e *Error) error {
	b := make([]byte, 0, 128)
	b = append(b, "data: "...)
	b = append(b, e.JSON()...)
	b = append(b, "\n\n"...)
	_, err := w.Write(b)
	return err
}
