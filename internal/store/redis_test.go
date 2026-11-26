package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"math"
	mrand "math/rand/v2"
	"net"
	"os"
	"strconv"
	"testing"
	"time"
)

// openRedis connects to the own container tracer-redis (make stores); every test uses names of its own.
func openRedis(t *testing.T) (*Limits, string) {
	t.Helper()
	url := os.Getenv("TRACER_REDIS_URL")
	if url == "" {
		t.Skip("TRACER_REDIS_URL not set")
	}
	l, _, err := OpenRedis(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	var b [6]byte
	_, _ = rand.Read(b[:])
	return l, "t" + hex.EncodeToString(b[:])
}

// spec is the shared bucket written in Go the way the script computes it (milliseconds, floats): the script must
// give the same grants and waits for the same random sequence.
type spec struct{ tokens, at float64 }

func (s *spec) take(limit, per, need, want, now float64) (int64, int64) {
	if s.at == 0 {
		s.tokens, s.at = limit, now
	}
	rate := limit / per
	if now > s.at {
		s.tokens = math.Min(limit, s.tokens+(now-s.at)*rate)
		s.at = now
	}
	if s.tokens >= need {
		got := math.Min(want, math.Floor(s.tokens))
		s.tokens -= got
		return int64(got), 0
	}
	return 0, int64(math.Ceil((need - s.tokens) / rate))
}

func TestLuaBucketEqualsGo(t *testing.T) {
	l, name := openRedis(t)
	ctx := context.Background()
	r := mrand.New(mrand.NewPCG(7, 7))
	var s spec
	now := float64(1_700_000_000_000)
	for i := range 2000 {
		now += float64(r.IntN(4) * 50) // 0..150 ms in steps of 50
		need := int64(1 + r.IntN(30))
		want := need + int64(r.IntN(60))
		got, wait, err := l.takeAt(ctx, name, 600, time.Minute, need, want, strconv.FormatInt(int64(now), 10))
		if err != nil {
			t.Fatal(err)
		}
		g, w := s.take(600, 60000, float64(need), float64(want), now)
		if got != g || wait.Milliseconds() != w {
			t.Fatalf("step %d (need %d want %d): Lua got %d wait %v, Go got %d wait %dms", i, need, want, got, wait, g, w)
		}
	}
}

func TestRedisSlots(t *testing.T) {
	l, name := openRedis(t)
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		if ok, err := l.Acquire(ctx, name, id, 2, time.Minute); err != nil || !ok {
			t.Fatalf("%s: %v %v", id, ok, err)
		}
	}
	if ok, _ := l.Acquire(ctx, name, "c", 2, time.Minute); ok {
		t.Fatal("a third slot with limit 2")
	}
	if ok, _ := l.Acquire(ctx, name, "a", 2, time.Minute); !ok {
		t.Fatal("acquiring again with the same id was refused (R-a)")
	}
	if err := l.Release(ctx, name, "a"); err != nil {
		t.Fatal(err)
	}
	if err := l.Release(ctx, name, "a"); err != nil {
		t.Fatal("releasing twice:", err)
	}
	if ok, _ := l.Acquire(ctx, name, "c", 2, 50*time.Millisecond); !ok {
		t.Fatal("refused after a release")
	}
	time.Sleep(120 * time.Millisecond) // c's deadline passes without anybody (R-b)
	if ok, _ := l.Acquire(ctx, name, "d", 2, time.Minute); !ok {
		t.Fatal("a slot did not end at its deadline")
	}
}

func BenchmarkRedisTake(b *testing.B) {
	url := os.Getenv("TRACER_REDIS_URL")
	if url == "" {
		b.Skip("TRACER_REDIS_URL not set")
	}
	l, _, err := OpenRedis(context.Background(), url)
	if err != nil {
		b.Fatal(err)
	}
	defer l.Close()
	ctx := context.Background()
	for b.Loop() {
		if _, _, err := l.Take(ctx, "bench", 1<<40, time.Minute, 1, 1); err != nil {
			b.Fatal(err)
		}
	}
}

func TestRedisTakeUsesRedisTime(t *testing.T) {
	l, name := openRedis(t)
	got, wait, err := l.Take(context.Background(), name, 10, time.Minute, 4, 6)
	if err != nil || got != 6 || wait != 0 {
		t.Fatalf("first block: %d %v %v", got, wait, err)
	}
	got, wait, err = l.Take(context.Background(), name, 10, time.Minute, 5, 5)
	if err != nil || got != 0 || wait <= 0 {
		t.Fatalf("4 left, 5 needed: %d %v %v", got, wait, err)
	}
}

func TestOpenFailures(t *testing.T) {
	ctx := context.Background()
	if _, err := Open(ctx, "postgres://x", ""); err == nil {
		t.Error("an empty instance name was accepted")
	}
	if _, err := Open(ctx, "::not a url", "gw"); err == nil {
		t.Error("a bad URL was accepted")
	}
	if _, _, err := OpenRedis(ctx, "::not a url"); err == nil {
		t.Error("a bad Redis URL was accepted")
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, warning, err := OpenRedis(cctx, "redis://127.0.0.1:1/0"); err != nil || warning == "" {
		t.Errorf("an unreachable Redis at start is a warning (BUG-62): %v %q", err, warning)
	}
}

// BUG-59: a stalled Redis (accepts, never answers) held a request up to go-redis's 3 s read timeout instead of
// the 50 ms after which limits count here; BUG-62: Redis unreachable at start stopped the gateway from starting,
// although Redis is optional and is handled like an outage later (failed first).
func TestBUG59And62ARedisThatDoesNotAnswer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go io.Copy(io.Discard, c) // reads, never writes
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	t0 := time.Now()
	l, warning, err := OpenRedis(ctx, "redis://"+ln.Addr().String()+"/0")
	if err != nil || l == nil || warning == "" {
		t.Fatalf("an unreachable Redis at start must be a warning, not a failure: %v %q", err, warning)
	}
	defer l.Close()
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("opening took %v", d)
	}
	tctx, tcancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer tcancel()
	t0 = time.Now()
	if _, _, err := l.Take(tctx, "x", 10, time.Minute, 1, 1); err == nil {
		t.Fatal("no error from a Redis that never answers")
	}
	if d := time.Since(t0); d > 500*time.Millisecond {
		t.Fatalf("a take waited %v, its deadline was 50 ms", d)
	}
}

// R-d: with Redis gone every call says so with an error (the caller then counts here); an acquire that failed
// never reports the slot as held.
func TestRedisDownEveryCallFails(t *testing.T) {
	cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	l, warning, err := OpenRedis(cctx, "redis://127.0.0.1:1/0")
	if err != nil || warning == "" {
		t.Fatalf("%v %q", err, warning)
	}
	defer l.Close()
	if ok, err := l.Acquire(cctx, "x", "id", 5, time.Minute); err == nil || ok {
		t.Errorf("acquire: %v %v", ok, err)
	}
	if err := l.Release(cctx, "x", "id"); err == nil {
		t.Error("release reported success")
	}
	if got, _, err := l.Take(cctx, "x", 10, time.Minute, 1, 1); err == nil || got != 0 {
		t.Errorf("take: %d %v", got, err)
	}
}
