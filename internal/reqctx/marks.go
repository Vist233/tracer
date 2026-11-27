package reqctx

import "time"

// Mark names a moment in a request's life (controls.md §8).
type Mark uint8

const (
	Recv      Mark = iota // request headers read
	BodyRead              // body fully read
	Parsed                // body parsed and validated
	Authed                // key checked
	Limited               // limits and reservation done
	Routed                // decision made
	Admitted              // left the admission queue
	UpSend                // the first attempt asked for an upstream connection (later attempts do not move it)
	UpGetConn             // upstream connection asked for (the last attempt)
	UpConn                // upstream connection ready
	UpFirst               // response headers from upstream
	UpEvent               // first event (or the whole non-stream answer) in hand
	UpContent             // first event with content from upstream
	ClFirst               // first byte flushed to client
	ClContent             // first content flushed to client: the client-view TTFT point
	UpLast                // last byte from upstream
	ClLast                // last byte to client
	Done                  // settled and recorded
	NumMarks
)

var markNames = [NumMarks]string{"recv", "body_read", "parsed", "authed", "limited", "routed",
	"admitted", "up_send", "up_get_conn", "up_conn", "up_first", "up_event", "up_content", "cl_first", "cl_content", "up_last", "cl_last", "done"}

func (m Mark) String() string {
	if m < NumMarks {
		return markNames[m]
	}
	return "unknown"
}

// Marks holds monotonic offsets from Start. An offset of zero means "not reached" (Start itself is
// Recv, which is set to one nanosecond at the least so it is distinguishable).
type Marks struct {
	Start time.Time
	at    [NumMarks]time.Duration
}

// Set records m at now. now must come from the same monotonic clock as Start.
func (m *Marks) Set(k Mark, now time.Time) {
	d := now.Sub(m.Start)
	if d <= 0 {
		d = 1
	}
	m.at[k] = d
}

// SetOnce records m at now unless it was reached already.
func (m *Marks) SetOnce(k Mark, now time.Time) {
	if m.at[k] == 0 {
		m.Set(k, now)
	}
}

// Get returns the offset of k and whether it was reached.
func (m *Marks) Get(k Mark) (time.Duration, bool) {
	d := m.at[k]
	return d, d != 0
}

// Between returns to − from when both were reached.
func (m *Marks) Between(from, to Mark) (time.Duration, bool) {
	a, ok1 := m.Get(from)
	b, ok2 := m.Get(to)
	if !ok1 || !ok2 {
		return 0, false
	}
	return b - a, true
}

// TTFT is the client-view time to first token: the first content flushed, ClContent − Recv (D-43).
func (m *Marks) TTFT() (time.Duration, bool) { return m.Between(Recv, ClContent) }

// TTFB is the time to the first byte flushed to the client: ClFirst − Recv (kept for analysis).
func (m *Marks) TTFB() (time.Duration, bool) { return m.Between(Recv, ClFirst) }

// QueueWait is time spent in the admission queue: Admitted − Routed.
func (m *Marks) QueueWait() (time.Duration, bool) { return m.Between(Routed, Admitted) }

// TPOT is the mean time per output token after the first: (ClLast − ClContent) / (n − 1).
func (m *Marks) TPOT(outputTokens int) (time.Duration, bool) {
	d, ok := m.Between(ClContent, ClLast)
	if !ok || outputTokens < 2 {
		return 0, false
	}
	return d / time.Duration(outputTokens-1), true
}
