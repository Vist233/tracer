package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Vist233/tracer/internal/auth"
	"github.com/Vist233/tracer/internal/config"
)

// Keys with the real database (v1.2). Needs TRACER_PG_URL (the own container tracer-postgres); each test has a
// schema of its own.

func pgSchema(t *testing.T) (url string, db *pgx.Conn) {
	t.Helper()
	base := os.Getenv("TRACER_PG_URL")
	if base == "" {
		t.Skip("TRACER_PG_URL not set")
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	schema := "e_" + hex.EncodeToString(b[:])
	ctx := context.Background()
	db, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "CREATE SCHEMA "+schema+"; SET search_path TO "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		db.Close(context.Background())
	})
	return base + "&search_path=" + schema, db
}

func newKey() string { k, _, _ := auth.Generate(); return k }

func withStore(url string) func(*config.Config) {
	return func(c *config.Config) {
		c.Store = config.Store{PostgresEnv: "TRACER_PG_URL", Instance: "gw-test", PostgresURL: url, AdminEnv: "T", AdminToken: adminToken}
		c.Timeouts.KeyReload = config.D(time.Second)
	}
}

const adminToken = "admin-token-0123456789-0123456789-abc"

var lastErr atomic.Value

// call returns the status, or 0 when the request could not be sent. Safe from any goroutine.
func call(addr, key string, body []byte) int {
	req, _ := http.NewRequest("POST", "http://"+addr+"/v1/chat/completions", bytes.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		lastErr.Store(err.Error())
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

func waitStatus(t *testing.T, addr, key string, want int, within time.Duration) time.Duration {
	t.Helper()
	t0 := time.Now()
	for call(addr, key, []byte(streamBody())) != want {
		if time.Since(t0) > within {
			t.Fatalf("not %d after %v", want, within)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return time.Since(t0)
}

func TestKeysWithTheDatabase(t *testing.T) {
	url, db := pgSchema(t)
	up := fakeUpstream(t, 0, 2)
	g := start(t, up.URL, withStore(url)) // migrates the empty schema
	ctx := context.Background()
	if code := call(g.public, "", []byte(streamBody())); code != 401 {
		t.Fatalf("no key: %d", code)
	}
	key := newKey()
	h := sha256.Sum256([]byte(key))
	if _, err := db.Exec(ctx, `INSERT INTO accounts (name) VALUES ('a'); INSERT INTO keys (account_id, hash, prefix) SELECT id, '\x`+hex.EncodeToString(h[:])+`', 'sk-x' FROM accounts`); err != nil {
		t.Fatal(err)
	}
	created := waitStatus(t, g.public, key, 200, 3*time.Second)
	if _, err := db.Exec(ctx, `UPDATE keys SET revoked_at = now()`); err != nil {
		t.Fatal(err)
	}
	revoked := waitStatus(t, g.public, key, 401, 3*time.Second)
	t.Logf("a new key worked after %v, a revoked one stopped after %v (reload every 1 s; 5 s in production)", created.Round(time.Millisecond), revoked.Round(time.Millisecond))

	// 1,000 requests with wrong keys and 1 MB bodies: every one that reaches the gateway is refused, none is read,
	// the body budget never holds a byte. Each refusal closes its connection (the body is not read), so many in a
	// few seconds exhaust the test machine's local sockets; a request the client could not send is counted apart.
	body := []byte(`{"model":"qwen3.6","messages":[{"role":"user","content":"` + strings.Repeat("x", 1<<20) + `"}]}`)
	var peak atomic.Int64
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			var v int64
			if s := metric(t, g.ops, "tracer_body_bytes"); s != "" && s != "0" {
				v = 1
			}
			if v > peak.Load() {
				peak.Store(v)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	t0 := time.Now()
	var wg sync.WaitGroup
	var refused atomic.Int64
	var unsent, wrong atomic.Int64
	var otherMu sync.Mutex
	otherCodes := map[int]int{}
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				switch code := call(g.public, newKey(), body); code {
				case 401:
					refused.Add(1)
				case 0:
					unsent.Add(1)
				default:
					wrong.Add(1)
					otherMu.Lock()
					otherCodes[code]++
					otherMu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	if wrong.Load() != 0 || refused.Load() < 800 || peak.Load() != 0 {
		t.Fatalf("refused %d, answered otherwise %d %v, not sent %d (last error %v); body budget used: %v", refused.Load(), wrong.Load(), otherCodes, unsent.Load(), lastErr.Load(), peak.Load() != 0)
	}
	t.Logf("%d wrong keys with 1 MB bodies refused in %v (%v each, 10 clients), %d not sent by the client; body memory used: none", refused.Load(), time.Since(t0).Round(time.Millisecond), (time.Since(t0) / 1000).Round(time.Microsecond), unsent.Load())
}

// v1.3 end to end: a key made through the admin API works on the public side and stops when revoked there.
func TestAdminAPIWithTheDatabase(t *testing.T) {
	url, _ := pgSchema(t)
	up := fakeUpstream(t, 0, 2)
	g := start(t, up.URL, withStore(url))
	adm := func(method, path, body string) (int, map[string]any) {
		req, _ := http.NewRequest(method, "http://"+g.admin+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+adminToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var v map[string]any
		json.NewDecoder(resp.Body).Decode(&v)
		return resp.StatusCode, v
	}
	if code, _ := adm("POST", "/admin/accounts", `{"name":"alice"}`); code != 201 {
		t.Fatalf("account: %d", code)
	}
	code, k := adm("POST", "/admin/keys", `{"account_id":1,"name":"agent"}`)
	key, _ := k["key"].(string)
	if code != 201 || len(key) != 46 {
		t.Fatalf("key: %d %v", code, k)
	}
	waitStatus(t, g.public, key, 200, 3*time.Second)
	if code, _ := adm("POST", "/admin/keys/1/revoke", ""); code != 200 {
		t.Fatalf("revoke: %d", code)
	}
	waitStatus(t, g.public, key, 401, 3*time.Second)
	// The public listener never serves the admin API.
	resp, err := http.Get("http://" + g.public + "/admin/accounts")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("admin API on the public listener: %d", resp.StatusCode)
	}
	// Nothing written by the gateway contains the key.
	g.stop()
	files, _ := filepath.Glob(filepath.Join(g.logDir, "*"))
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if bytes.Contains(b, []byte(key)) || bytes.Contains(b, []byte(key[8:])) {
			t.Fatalf("the key is in %s", f)
		}
	}
}

// BUG-40: /v1/models answered without a key while keys were on, and listed every model to every key.
func TestBUG40ModelsNeedAKeyAndShowTheKeysModels(t *testing.T) {
	url, db := pgSchema(t)
	up := fakeUpstream(t, 0, 1)
	g := start(t, up.URL, func(c *config.Config) {
		withStore(url)(c)
		c.Channels[0].Models = map[string]string{"qwen3.6": "qwen3.6", "other": "other"}
		c.Routing = map[string][]string{"qwen3.6": {"fake"}, "other": {"fake"}}
	})
	key := newKey()
	h := sha256.Sum256([]byte(key))
	if _, err := db.Exec(context.Background(), `INSERT INTO accounts (name) VALUES ('a'); INSERT INTO keys (account_id, hash, prefix, models) SELECT id, '\x`+hex.EncodeToString(h[:])+`', 'sk-x', '{qwen3.6}' FROM accounts`); err != nil {
		t.Fatal(err)
	}
	get := func(k string) (int, string) {
		req, _ := http.NewRequest("GET", "http://"+g.public+"/v1/models", nil)
		if k != "" {
			req.Header.Set("Authorization", "Bearer "+k)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, _ := get(""); code != 401 {
		t.Fatalf("no key: %d", code)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		code, body := get(key)
		if code == 200 {
			if !strings.Contains(body, `"qwen3.6"`) || strings.Contains(body, `"other"`) {
				t.Fatalf("models of the key: %s", body)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the key never worked: %d", code)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The admin API shows the running channels (never their address or key) and /metrics counts resting places:
// before, a rest was visible only in the request log.
func TestAdminChannelsAndRestingPlacesWithTheDatabase(t *testing.T) {
	url, _ := pgSchema(t)
	var refuse atomic.Bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse.Load() {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(429)
			io.WriteString(w, `{"error":{"message":"slow down"}}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`)
	}))
	t.Cleanup(up.Close)
	const upstreamKey = "sk-upstream-secret-0123456789"
	g := start(t, up.URL, func(c *config.Config) {
		withStore(url)(c)
		c.Channels[0].APIKey = upstreamKey
	})
	adm := func(path string) (int, string) {
		req, _ := http.NewRequest("GET", "http://"+g.admin+path, nil)
		req.Header.Set("Authorization", "Bearer "+adminToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	post := func(path, body string) {
		req, _ := http.NewRequest("POST", "http://"+g.admin+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+adminToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	post("/admin/accounts", `{"name":"alice"}`)
	req, _ := http.NewRequest("POST", "http://"+g.admin+"/admin/keys", strings.NewReader(`{"account_id":1}`))
	req.Header.Set("Authorization", "Bearer "+adminToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var k struct{ Key string }
	json.NewDecoder(resp.Body).Decode(&k)
	resp.Body.Close()
	nonStream := []byte(`{"model":"qwen3.6","messages":[{"role":"user","content":"hi"}]}`)
	for end := time.Now().Add(3 * time.Second); call(g.public, k.Key, nonStream) != 200; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the key never worked")
		}
	}
	if m := metric(t, g.ops, "tracer_places_resting"); m != "0" {
		t.Fatalf("resting before any refusal: %q", m)
	}
	refuse.Store(true)
	if code := call(g.public, k.Key, nonStream); code == 200 {
		t.Fatalf("a refusing upstream answered %d", code)
	}
	if m := metric(t, g.ops, "tracer_places_resting"); m == "0" || m == "" {
		t.Fatalf("resting after a 429 with Retry-After: %q", m)
	}
	code, body := adm("/admin/channels")
	var chans []struct {
		ID     string
		Models map[string]string
		Places []struct {
			Model      string
			Requests   uint64
			Inflight   int64
			RestUntil  *time.Time `json:"rest_until"`
			RestReason string     `json:"rest_reason"`
			Resting    bool
		}
	}
	if code != 200 || json.Unmarshal([]byte(body), &chans) != nil || len(chans) != 1 || chans[0].ID != "fake" || chans[0].Models["qwen3.6"] != "qwen3.6" {
		t.Fatalf("channels: %d %s", code, body)
	}
	resting := 0
	for _, p := range chans[0].Places {
		if p.Inflight != 0 || p.Requests < 2 {
			t.Errorf("place %+v", p)
		}
		if p.Resting {
			resting++
			if p.RestUntil == nil || time.Until(*p.RestUntil) < 30*time.Second {
				t.Errorf("rest until %v", p.RestUntil)
			}
			if p.RestReason != "rate" { // a 429 (SEC-4)
				t.Errorf("rest reason %q, want rate", p.RestReason)
			}
		}
	}
	if m := metric(t, g.ops, "tracer_places_resting"); strconv.Itoa(resting) != m {
		t.Errorf("admin shows %d resting, metrics %s", resting, m)
	}
	if strings.Contains(body, upstreamKey) || strings.Contains(body, up.URL) {
		t.Fatalf("the channel's key or address is shown: %s", body)
	}
	// The read endpoints are on the admin listener only.
	for _, path := range []string{"/admin/channels", "/admin/prices", "/admin/usage", "/admin/accounts/1/entries"} {
		resp, err := http.Get("http://" + g.public + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 404 {
			t.Errorf("%s on the public listener: %d", path, resp.StatusCode)
		}
	}
}
