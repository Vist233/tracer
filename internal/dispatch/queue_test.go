package dispatch

import (
	"context"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/proxy"
	"github.com/Vist233/tracer/internal/reqctx"
)

// Every order of requests asking for a turn, giving it back and leaving, against rules written from the
// outside: at most one holder; a turn is never lost (someone waits → someone holds); round robin (between two
// turns of one key, every key that was already waiting gets one); a request that left never gets a turn.
func TestEveryOrderOfTurns(t *testing.T) {
	keys := []int64{1, 1, 2, 3} // requests 0 and 1 share key 1
	depth := 8
	if s := os.Getenv("TRACER_DEPTH"); s != "" {
		depth, _ = strconv.Atoi(s)
	}
	if testing.Short() {
		depth = 6
	}
	type req struct {
		state  int // 0 idle, 1 waiting for a turn, 2 holding, 3 left
		cancel context.CancelFunc
		got    chan bool
		since  int // grant count when it started waiting
		ahead  int // requests of its key already waiting then
		at     int // grant count when it got the turn (-1: not yet)
	}
	var histories int
	// moves: r*3+0 ask, r*3+1 give (holder), r*3+2 leave (waiting)
	var walk func(h []int)
	walk = func(h []int) {
		q := newTurns(8, 100)
		rs := make([]req, len(keys))
		var grants []int64 // keys in the order they got the turn
		fatal := func(f string, a ...any) { t.Fatalf("history %v: "+f, append([]any{h}, a...)...) }
		settle := func(r int) { // wait until request r holds the turn or is parked in the ring
			for range 2000 {
				select {
				case ok := <-rs[r].got:
					if !ok {
						rs[r].state = 3
					} else {
						rs[r].state = 2
						rs[r].at = len(grants)
						grants = append(grants, keys[r])
					}
					return
				default:
				}
				want := 0 // requests of this key waiting for a turn, r included
				for i := range rs {
					if keys[i] == keys[r] && rs[i].state == 1 {
						want++
					}
				}
				q.mu.Lock()
				parked := len(q.ready[keys[r]]) == want
				q.mu.Unlock()
				if parked {
					return
				}
				time.Sleep(10 * time.Microsecond)
			}
			fatal("request %d neither got a turn nor parked", r)
		}
		collect := func() { // a give or a leave hands the turn to at most one waiting request: wait for it
			q.mu.Lock()
			held := q.held
			q.mu.Unlock()
			for range 5000 {
				if !held {
					return
				}
				for i := range rs {
					if rs[i].state == 2 {
						return
					}
					if rs[i].state == 1 {
						select {
						case ok := <-rs[i].got:
							if ok {
								rs[i].state = 2
								rs[i].at = len(grants)
								grants = append(grants, keys[i])
								return
							}
							rs[i].state = 3
						default:
						}
					}
				}
				time.Sleep(5 * time.Microsecond)
			}
			fatal("the turn was handed over but nobody got it")
		}
		for _, m := range h {
			r, op := m/3, m%3
			switch op {
			case 0:
				ctx, cancel := context.WithCancel(context.Background())
				ahead := 0
				for i := range rs {
					if keys[i] == keys[r] && rs[i].state == 1 {
						ahead++
					}
				}
				rs[r].cancel, rs[r].got, rs[r].state, rs[r].since, rs[r].ahead, rs[r].at = cancel, make(chan bool, 1), 1, len(grants), ahead, -1
				go func(r int) { rs[r].got <- q.take(ctx, keys[r]) }(r)
				settle(r)
			case 1:
				q.give()
				rs[r].state = 3
				collect()
			case 2:
				rs[r].cancel()
				ok := <-rs[r].got
				if ok {
					rs[r].state = 2 // it had just been given the turn; giving it on is its holder's job
					grants = append(grants, keys[r])
				} else {
					rs[r].state = 3
				}
				collect()
			}
			holders, waiting := 0, 0
			for i := range rs {
				switch rs[i].state {
				case 2:
					holders++
				case 1:
					waiting++
				}
			}
			if holders > 1 {
				fatal("%d holders", holders)
			}
			if waiting > 0 && holders == 0 {
				fatal("%d waiting and nobody holds the turn: a lost turn", waiting)
			}
		}
		// round robin: while a request waits, no other key gets more turns than the requests of its own key that
		// were ahead of it, plus one
		for i := range rs {
			if rs[i].since < 0 || (rs[i].state != 1 && rs[i].at < 0) || rs[i].cancel == nil {
				continue
			}
			end := len(grants)
			if rs[i].at >= 0 {
				end = rs[i].at
			}
			counts := map[int64]int{}
			for _, k := range grants[rs[i].since:end] {
				if counts[k]++; k != keys[i] && counts[k] > rs[i].ahead+1 {
					fatal("key %d got %d turns while request %d (key %d, %d ahead) waited", k, counts[k], i, keys[i], rs[i].ahead)
				}
			}
		}
		for i := range rs { // end: everybody leaves
			if rs[i].state == 1 {
				rs[i].cancel()
				<-rs[i].got
			}
		}
		histories++
		if len(h) == depth {
			return
		}
		holding := -1
		for i := range rs {
			if rs[i].state == 2 {
				holding = i
			}
		}
		for i := range rs {
			switch rs[i].state {
			case 0:
				walk(append(append([]int(nil), h...), i*3))
			case 1:
				walk(append(append([]int(nil), h...), i*3+2))
			}
		}
		if holding >= 0 {
			walk(append(append([]int(nil), h...), holding*3+1))
		}
	}
	walk(nil)
	t.Logf("%d histories to depth %d", histories, depth)
}

func TestTurnsBounds(t *testing.T) {
	q := newTurns(2, 3)
	first, second, third := q.admit(1), q.admit(1), q.admit(1)
	if !first || !second || third {
		t.Fatal("a key's bound was not kept")
	}
	if !q.admit(2) || q.admit(3) {
		t.Fatal("the model's bound was not kept")
	}
	q.leave(1)
	if !q.admit(3) {
		t.Fatal("leave did not make room")
	}
}

// Round robin with real goroutines: key 1 has ten requests waiting, key 2 one; key 2 gets the second turn.
func TestTurnsRoundRobin(t *testing.T) {
	q := newTurns(100, 100)
	if !q.take(context.Background(), 9) {
		t.Fatal("the first take did not hold the turn")
	}
	order := make(chan int64, 20)
	for i := range 10 {
		go func() {
			if q.take(context.Background(), 1) {
				order <- 1
			}
		}()
		_ = i
	}
	waitParked(t, q, 1, 10)
	go func() {
		if q.take(context.Background(), 2) {
			order <- 2
		}
	}()
	waitParked(t, q, 2, 1)
	q.give() // 9 is done
	first := <-order
	q.give()
	second := <-order
	if first != 1 || second != 2 {
		t.Fatalf("turns went to %d then %d; key 2 must not wait behind all of key 1", first, second)
	}
	for range 9 {
		q.give()
		<-order
	}
	q.give()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.held || len(q.ring) != 0 {
		t.Fatal("the queue is not empty at the end")
	}
}

func waitParked(t *testing.T, q *turns, key int64, n int) {
	t.Helper()
	for range 5000 {
		q.mu.Lock()
		k := len(q.ready[key])
		q.mu.Unlock()
		if k == n {
			return
		}
		time.Sleep(100 * time.Microsecond)
	}
	t.Fatalf("key %d: not %d parked", key, n)
}

// A turn handed to a request just as it gives up is handed on, not lost (the race take's two selects allow).
func TestAbandonHandsOnATurnGivenAtTheLastMoment(t *testing.T) {
	q := newTurns(8, 8)
	q.take(context.Background(), 1) // 1 holds
	a, b := make(chan struct{}), make(chan struct{})
	q.mu.Lock()
	q.ready[2], q.ready[3], q.ring = []chan struct{}{a}, []chan struct{}{b}, []int64{2, 3}
	q.passLocked() // 1 gives: the turn goes to a (key 2) ...
	q.mu.Unlock()
	q.abandon(2, a) // ... which gave up at that moment
	select {
	case <-b:
	default:
		t.Fatal("the turn handed to a request that left was lost")
	}
}

// A key leaving the ring before the next key's turn does not move the turn past it.
func TestLeavingKeepsTheNextKey(t *testing.T) {
	q := newTurns(8, 8)
	c1, c2, c3 := make(chan struct{}), make(chan struct{}), make(chan struct{})
	q.mu.Lock()
	q.held = true
	q.ready[1], q.ready[2], q.ready[3] = []chan struct{}{c1}, []chan struct{}{c2}, []chan struct{}{c3}
	q.ring, q.pos = []int64{1, 2, 3}, 2 // key 3 is next
	q.removeLocked(1, c1)
	q.passLocked()
	q.mu.Unlock()
	select {
	case <-c3:
	default:
		t.Fatal("the turn went past key 3 after key 1 left")
	}
}

// A reload while a request waits: the next try uses the new table, not the one read when the request came in
// (the old table may name channels that are gone, with old keys, for up to queue.max_wait).
func TestAWaitingRequestSeesAReload(t *testing.T) {
	clk := clock.NewFake(t0)
	var mu sync.Mutex
	var sent []string
	s := stage(t, func(_ context.Context, _ http.ResponseWriter, _ *reqctx.RequestContext, u *proxy.Upstream, _ protocol.Pieces) (proxy.Failure, error) {
		mu.Lock()
		sent = append(sent, u.Name)
		mu.Unlock()
		if u.Name == "a" {
			return proxy.Failure{Status: 429, Header: http.Header{"Retry-After": {"5"}}}, &protocol.Error{Status: 429}
		}
		return proxy.Failure{}, nil
	}, clk, "a")
	rc := request(t, body)
	_ = s.Run(context.Background(), httptest.NewRecorder(), rc) // a rests for 5 s (no queue yet: 503 at once)
	rc.Finish()
	s.SetQueue(10*time.Second, 8, 1000)

	done := make(chan error, 1)
	go func() {
		rc := request(t, body)
		defer rc.Finish()
		done <- s.Run(context.Background(), httptest.NewRecorder(), rc)
	}()
	q := s.queueFor("pub")
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		q.mu.Lock()
		n := q.total
		q.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the request did not wait")
		}
	}
	if err := s.Load(specs(t, "b"), map[string][]string{"pub": {"b"}}, proxy.UpstreamOptions{MaxIdleConns: 1}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(5 * time.Second)
	select {
	case err := <-done:
		mu.Lock()
		defer mu.Unlock()
		if err != nil || strings.Join(sent, ",") != "a,b" {
			t.Fatalf("sent %v, err %v: the waiting request kept the old table", sent, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting request did not end")
	}
}

// Many users on one model whose places rest and open at random, with real goroutines and a real clock:
// 300 requests on 20 keys, deadlines from 50 ms to 3 s, some clients leave early. Rules: every request ends
// (no lost turn: the test ends); nobody waits past min(max_wait, its deadline) plus the time to decide; every
// lease, queue place and turn is given back; the per-key bound refuses some (15 requests per key, 8 allowed).
func TestUsersRaceQueue(t *testing.T) {
	const maxWait = 1500 * time.Millisecond
	var sendMu sync.Mutex
	rnd := rand.New(rand.NewPCG(1, 2))
	s := stage(t, func(ctx context.Context, _ http.ResponseWriter, _ *reqctx.RequestContext, _ *proxy.Upstream, _ protocol.Pieces) (proxy.Failure, error) {
		sendMu.Lock()
		busy := rnd.Float64() < 0.15
		sendMu.Unlock()
		if busy {
			return proxy.Failure{Status: 429, Header: http.Header{"Retry-After": {"1"}}}, &protocol.Error{Status: 429}
		}
		select {
		case <-time.After(2 * time.Millisecond):
		case <-ctx.Done():
		}
		return proxy.Failure{}, nil
	}, clock.Real{}, "a", "b")
	s.SetQueue(maxWait, 8, 1000)
	var wg sync.WaitGroup
	var late, ok, refused atomic.Int64
	for i := range 300 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			deadline := time.Duration(50+(i*37)%2950) * time.Millisecond
			ctx, cancel := context.WithTimeout(context.Background(), deadline)
			defer cancel()
			if i%7 == 0 { // this client leaves early, while it may be waiting
				go func() { time.Sleep(time.Duration(i%300) * time.Millisecond); cancel() }()
			}
			time.Sleep(time.Duration(i%50) * 10 * time.Millisecond)
			rc := request(t, body)
			rc.Who = &reqctx.Principal{KeyID: int64(i % 20)}
			start := time.Now()
			err := s.Run(ctx, httptest.NewRecorder(), rc)
			rc.Finish()
			if took := time.Since(start); took > min(maxWait, deadline)+300*time.Millisecond {
				late.Add(1)
				t.Errorf("request %d took %v (deadline %v): %v", i, took, deadline, err)
			}
			if err == nil {
				ok.Add(1)
			} else {
				refused.Add(1)
			}
		}()
	}
	wg.Wait()
	idle(t, s)
	q := s.queueFor("pub")
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.held || q.total != 0 || len(q.ring) != 0 || len(q.ready) != 0 || len(q.waiting) != 0 || s.m.waiting.Load() != 0 {
		t.Fatalf("queue not empty at the end: held %v total %d ring %v ready %d waiting %v gauge %d", q.held, q.total, q.ring, len(q.ready), q.waiting, s.m.waiting.Load())
	}
	t.Logf("ok %d, refused %d, queued %v, queue full %v", ok.Load(), refused.Load(), s.m.Queued.Value(), s.m.QueueFull.Value())
	if ok.Load() == 0 || s.m.Queued.Value() == 0 {
		t.Fatal("nothing was served or nothing waited: the test does not exercise the queue")
	}
}
