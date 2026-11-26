package store

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
)

// cutter is a TCP proxy in front of PostgreSQL that, when armed with a marker, lets the client's message that
// contains it through and cuts the connection at the server's first byte after it: the server did the work
// (for a COMMIT: committed) and the client never hears it. This is the "committed, reply lost" case of
// phases/step-4-accounts.md §14.4, which a lock timeout or a killed backend cannot produce.
type cutter struct {
	ln     net.Listener
	target string
	marker atomic.Pointer[[]byte]
	cuts   atomic.Int64
	wg     sync.WaitGroup
}

func newCutter(t *testing.T, target string) *cutter {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &cutter{ln: ln, target: target}
	c.wg.Add(1)
	go c.accept()
	t.Cleanup(func() { ln.Close(); c.wg.Wait() })
	return c
}

// arm cuts after the next client message containing marker (case-insensitive), once.
func (c *cutter) arm(marker string) { m := bytes.ToLower([]byte(marker)); c.marker.Store(&m) }

func (c *cutter) accept() {
	defer c.wg.Done()
	for {
		cl, err := c.ln.Accept()
		if err != nil {
			return
		}
		sv, err := net.Dial("tcp", c.target)
		if err != nil {
			cl.Close()
			continue
		}
		var armed atomic.Bool // this connection sent the marker: cut at the server's next byte
		closeBoth := func() { cl.Close(); sv.Close() }
		c.wg.Add(2)
		go func() { // client → server
			defer c.wg.Done()
			buf := make([]byte, 32<<10)
			for {
				n, err := cl.Read(buf)
				if n > 0 {
					if m := c.marker.Load(); m != nil && len(*m) > 0 && bytes.Contains(bytes.ToLower(buf[:n]), *m) {
						if c.marker.CompareAndSwap(m, nil) {
							armed.Store(true)
						}
					}
					if _, werr := sv.Write(buf[:n]); werr != nil {
						closeBoth()
						return
					}
				}
				if err != nil {
					closeBoth()
					return
				}
			}
		}()
		go func() { // server → client
			defer c.wg.Done()
			buf := make([]byte, 32<<10)
			for {
				n, err := sv.Read(buf)
				if n > 0 && armed.Load() {
					c.cuts.Add(1)
					closeBoth()
					return
				}
				if n > 0 {
					if _, werr := cl.Write(buf[:n]); werr != nil {
						closeBoth()
						return
					}
				}
				if err != nil {
					if err != io.EOF {
						closeBoth()
					}
					closeBoth()
					return
				}
			}
		}()
	}
}

// through returns a store of the same schema whose connections go through a cutter.
func through(t *testing.T, dbURL, instance string) (*Store, *cutter) {
	t.Helper()
	u, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	c := newCutter(t, u.Host)
	u.Host = c.ln.Addr().String()
	q := u.Query()
	q.Set("pool_max_conns", "1") // one connection: the cut one is replaced, never reused
	u.RawQuery = q.Encode()
	s, err := Open(context.Background(), u.String(), instance)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, c
}

// Every money statement that commits (a beat is one idempotent update: setting beat = now() twice is once, and
// pgx sends a prepared statement's text only the first time, so it cannot be cut by its text), committed with
// its reply lost, then repeated: the effect is once, the three equations
// hold, and the lease the repeat reports is the database's (R-a, R-c).
func TestCommittedButTheReplyIsLost(t *testing.T) {
	ctx := context.Background()
	s, dbURL, acct := funded(t, 10_000)
	p, cut := through(t, dbURL, "gw-cut")
	if _, err := p.Grant(ctx, acct, 3000, 1); err != nil {
		t.Fatal(err)
	}
	lease := func() int64 {
		t.Helper()
		leases, _, err := p.Beat(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return leases[acct]
	}
	for _, step := range []struct {
		name   string
		marker string
		do     func() (int64, error) // returns the lease it reports
		want   int64                 // the lease after the step, done once
	}{
		{"grant", "commit", func() (int64, error) { g, err := p.Grant(ctx, acct, 2000, 1); return g.Lease, err }, 0},
		{"flush", "commit", func() (int64, error) {
			l, err := p.Flush(ctx, []Entry{{RequestID: "lost-1", AccountID: acct, Amount: -200}}, []Attempt{{RequestID: "lost-1", N: 1, Channel: "c"}})
			return l[acct], err
		}, 0}, // want filled below: a grant repeated is another block, so the lease is read, not assumed
		{"give back part", "commit", func() (int64, error) { return p.GiveBackPart(ctx, acct, 100) }, 0},
	} {
		t.Run(step.name, func(t *testing.T) {
			before := lease()
			cut.arm(step.marker)
			if _, err := step.do(); err == nil {
				t.Fatal("the reply was cut, yet no error")
			}
			if cut.cuts.Load() == 0 {
				t.Fatal("the cutter did not cut")
			}
			cut.cuts.Store(0)
			reported, err := step.do() // the caller repeats (the loop does, next second)
			if err != nil {
				t.Fatal(err)
			}
			tot := equations(t, s, acct)
			if got := lease(); got != reported {
				t.Fatalf("the repeat reported lease %d, the database holds %d", reported, got)
			}
			switch step.name {
			case "grant": // a repeated grant is a second block: more held, never lost (R-d: safe side)
				if reported != before+4000 { // 2000 each: more than a quarter of the free 7000 and 5000
					t.Fatalf("lease %d, want %d (two blocks of 2000)", reported, before+4000)
				}
			case "flush": // charged once
				if tot.Balance != 10_000-200 || reported != before-200 {
					t.Fatalf("balance %d lease %d (before %d): charged more than once", tot.Balance, reported, before)
				}
			case "give back part": // given back twice: at most the lease, never below 0
				if reported != before-200 {
					t.Fatalf("lease %d, want %d", reported, before-200)
				}
			}
		})
	}
}
