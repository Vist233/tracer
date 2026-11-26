package admin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Vist233/tracer/internal/store"
)

// Needs TRACER_PG_URL (the own container tracer-postgres); each test has a schema of its own.

const token = "test-token-0123456789-0123456789-abcdef"

func setup(t testing.TB) (*httptest.Server, *store.Store, *pgx.Conn) {
	t.Helper()
	base := os.Getenv("TRACER_PG_URL")
	if base == "" {
		t.Skip("TRACER_PG_URL not set")
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	schema := "a_" + hex.EncodeToString(b[:])
	ctx := context.Background()
	db, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "CREATE SCHEMA "+schema+"; SET search_path TO "+schema); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, base+"&search_path="+schema, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(Handler(st, token))
	t.Cleanup(func() {
		srv.Close()
		st.Close()
		db.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		db.Close(context.Background())
	})
	return srv, st, db
}

func do(t testing.TB, srv *httptest.Server, method, path, tok, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestAWholeLife(t *testing.T) {
	srv, st, db := setup(t)
	for _, tok := range []string{"", "wrong", token + "x"} {
		if code, _ := do(t, srv, "GET", "/admin/accounts", tok, ""); code != 401 {
			t.Fatalf("token %q: %d", tok, code)
		}
	}
	code, body := do(t, srv, "POST", "/admin/accounts", token, `{"name":"alice"}`)
	if code != 201 {
		t.Fatalf("%d %s", code, body)
	}
	if code, b := do(t, srv, "POST", "/admin/accounts/1/credit", token, `{"amount_micro_usd":5000000,"note":"start"}`); code != 200 {
		t.Fatalf("credit: %d %s", code, b)
	}
	if code, _ := do(t, srv, "POST", "/admin/accounts/1/credit", token, `{"amount_micro_usd":-1}`); code != 400 {
		t.Fatalf("a negative credit: %d", code)
	}
	if code, _ := do(t, srv, "POST", "/admin/accounts/9/credit", token, `{"amount_micro_usd":1}`); code != 404 {
		t.Fatalf("credit to a missing account: %d", code)
	}
	if code, b := do(t, srv, "GET", "/admin/accounts", token, ""); code != 200 || !strings.Contains(b, `"balance_micro_usd":5000000`) || !strings.Contains(b, `"name":"alice"`) {
		t.Fatalf("accounts: %d %s", code, b)
	}
	if code, _ := do(t, srv, "POST", "/admin/accounts", token, `{"name":"alice"}`); code != 409 {
		t.Fatalf("duplicate account: %d", code)
	}
	code, body = do(t, srv, "POST", "/admin/keys", token, `{"account_id":1,"name":"agent","models":["qwen3.6"],"limits":{"rpm":60}}`)
	var k struct {
		ID     int64  `json:"id"`
		Key    string `json:"key"`
		Prefix string `json:"prefix"`
	}
	if code != 201 || json.Unmarshal([]byte(body), &k) != nil || len(k.Key) != 46 || !strings.HasPrefix(k.Key, k.Prefix) {
		t.Fatalf("%d %s", code, body)
	}
	if code, _ := do(t, srv, "POST", "/admin/keys", token, `{"account_id":99}`); code != 400 {
		t.Fatalf("key of a missing account: %d", code)
	}
	if code, _ := do(t, srv, "POST", "/admin/keys", token, `{"account_id":1,"surprise":1}`); code != 400 {
		t.Fatalf("unknown field: %d", code)
	}
	if code, _ := do(t, srv, "POST", "/admin/prices", token, `{"model":"qwen3.6","input":300000,"cached":30000,"output":1200000,"max_output":4096}`); code != 201 {
		t.Fatalf("price: %d", code)
	}
	if code, _ := do(t, srv, "POST", "/admin/prices", token, `{"model":"m","input":-1,"cached":0,"output":0,"max_output":1}`); code != 400 {
		t.Fatalf("a negative price: %d", code)
	}
	snap, err := st.Snapshot(context.Background())
	if err != nil || len(snap.Keys) != 1 || len(snap.Prices) != 1 {
		t.Fatalf("snapshot %+v %v", snap, err)
	}
	if code, _ := do(t, srv, "POST", "/admin/keys/1/revoke", token, ""); code != 200 {
		t.Fatalf("revoke: %d", code)
	}
	if code, _ := do(t, srv, "POST", "/admin/keys/1/revoke", token, ""); code != 200 {
		t.Fatalf("revoke twice: %d", code)
	}
	if code, _ := do(t, srv, "POST", "/admin/keys/42/revoke", token, ""); code != 404 {
		t.Fatalf("revoke a missing key: %d", code)
	}
	if snap, _ := st.Snapshot(context.Background()); len(snap.Keys) != 0 {
		t.Fatal("a revoked key is still usable")
	}

	// Every change is audited in its own transaction; failed changes leave no audit row.
	_, body = do(t, srv, "GET", "/admin/audit", token, "")
	var rows []store.AuditRow
	if err := json.Unmarshal([]byte(body), &rows); err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, r := range rows {
		actions = append(actions, r.Action)
	}
	if got := strings.Join(actions, ","); got != "key.revoke,key.revoke,price.add,key.create,account.credit,account.create" {
		t.Fatalf("audit %s", got)
	}

	// The key appears once, in the answer to its creation: not in lists, not in the audit, not in the database.
	_, keys := do(t, srv, "GET", "/admin/keys?account_id=1", token, "")
	_, audit := do(t, srv, "GET", "/admin/audit?limit=100", token, "")
	var dump bytes.Buffer
	rowsDB, _ := db.Query(context.Background(), `SELECT row_to_json(t)::text FROM (SELECT * FROM keys) t UNION ALL SELECT row_to_json(a)::text FROM audit a`)
	for rowsDB.Next() {
		var s string
		rowsDB.Scan(&s)
		dump.WriteString(s)
	}
	rowsDB.Close()
	for name, s := range map[string]string{"key list": keys, "audit": audit, "database": dump.String()} {
		if strings.Contains(s, k.Key) || strings.Contains(s, k.Key[8:]) {
			t.Fatalf("the key appears in the %s", name)
		}
	}
}

// BenchmarkCreateKey: what one audited write costs (not on the request path).
func BenchmarkCreateKey(b *testing.B) {
	srv, _, _ := setup(b)
	do(b, srv, "POST", "/admin/accounts", token, `{"name":"a"}`)
	t0 := time.Now()
	for b.Loop() {
		if code, body := do(b, srv, "POST", "/admin/keys", token, `{"account_id":1}`); code != 201 {
			b.Fatal(code, body)
		}
	}
	_ = t0
}

// Every bad input gets a clear status, never a 500.
func TestBadInputs(t *testing.T) {
	srv, _, _ := setup(t)
	do(t, srv, "POST", "/admin/accounts", token, `{"name":"a"}`)
	for _, c := range []struct {
		method, path, body string
		want               int
	}{
		{"POST", "/admin/accounts", `{"name":""}`, 400},
		{"POST", "/admin/accounts", `not json`, 400},
		{"POST", "/admin/keys", `{"account_id":1,"limits":[1]}`, 400},
		{"POST", "/admin/keys", `{"account_id":0}`, 400},
		{"GET", "/admin/keys?account_id=x", ``, 400},
		{"POST", "/admin/keys/x/revoke", ``, 400},
		{"POST", "/admin/prices", `{"model":""}`, 400},
		{"GET", "/admin/audit?limit=0", ``, 400},
		{"GET", "/admin/audit?limit=x", ``, 400},
		{"POST", "/admin/accounts/x/credit", `{"amount_micro_usd":1}`, 400},
		{"POST", "/admin/accounts/1/credit", `{"amount_micro_usd":1,"x":1}`, 400},
		{"GET", "/admin/nothing", ``, 404},
		{"POST", "/admin/accounts", `{"name":"` + strings.Repeat("x", 2<<20) + `"}`, 400}, // over 1 MB
	} {
		if code, body := do(t, srv, c.method, c.path, token, c.body); code != c.want {
			t.Errorf("%s %s: %d, want %d (%.80s)", c.method, c.path, code, c.want, body)
		}
	}
	// A credit with an id, sent twice, counts once through the API too.
	for range 2 {
		do(t, srv, "POST", "/admin/accounts/1/credit", token, `{"amount_micro_usd":7,"id":"retry-1"}`)
	}
	if _, b := do(t, srv, "GET", "/admin/accounts", token, ""); !strings.Contains(b, `"balance_micro_usd":7`) {
		t.Fatalf("credited twice: %s", b)
	}
}

// Refusals in the store's own words: a constraint is the owner's mistake (400), a missing row 404, a name
// taken 409; nothing reaches the database's error text beyond its message.
func TestStoreRefusalsReachTheOwner(t *testing.T) {
	srv, _, _ := setup(t)
	do(t, srv, "POST", "/admin/accounts", token, `{"name":"a"}`)
	for _, c := range []struct {
		method, path, body string
		want               int
	}{
		{"POST", "/admin/accounts", `{"name":"a"}`, 409},
		{"POST", "/admin/accounts/99/credit", `{"amount_micro_usd":1}`, 404},
		{"POST", "/admin/accounts/99/credit", `{"amount_micro_usd":1,"id":"x"}`, 404},
		{"POST", "/admin/accounts/1/credit", `{"amount_micro_usd":0}`, 400},
		{"POST", "/admin/accounts/1/credit", `{"amount_micro_usd":-5}`, 400},
		{"POST", "/admin/keys", `{"account_id":99}`, 400},
		{"POST", "/admin/keys", `{"account_id":1,"limits":{"rpm":-1}}`, 400},
		{"POST", "/admin/keys", `{"account_id":1,"limits":{"models":{"m":{"models":{}}}}}`, 400},
		{"POST", "/admin/keys", `{"account_id":1,"limits":"60"}`, 400},
		{"POST", "/admin/keys/99/revoke", ``, 404},
		{"POST", "/admin/prices", `{"model":"m","input":-1,"cached":0,"output":0,"max_output":1}`, 400},
		{"POST", "/admin/prices", `{"model":"m","input":1,"cached":0,"output":0,"max_output":0}`, 400},
	} {
		if code, body := do(t, srv, c.method, c.path, token, c.body); code != c.want {
			t.Errorf("%s %s %s: %d, want %d (%.120s)", c.method, c.path, c.body, code, c.want, body)
		}
	}
	// A balance that would pass the int64 maximum is refused by the database (400), and nothing changes.
	_, created := do(t, srv, "POST", "/admin/accounts", token, `{"name":"rich"}`)
	var acct struct{ ID int64 }
	json.Unmarshal([]byte(created), &acct)
	rich := "/admin/accounts/" + strconv.FormatInt(acct.ID, 10) + "/credit"
	if code, body := do(t, srv, "POST", rich, token, `{"amount_micro_usd":9223372036854775807}`); code != 200 {
		t.Fatalf("first big credit: %d %s", code, body)
	}
	if code, body := do(t, srv, "POST", rich, token, `{"amount_micro_usd":1}`); code != 400 {
		t.Errorf("overflowing credit: %d %s", code, body)
	}
	if _, b := do(t, srv, "GET", "/admin/accounts", token, ""); !strings.Contains(b, `"balance_micro_usd":9223372036854775807`) {
		t.Errorf("balance changed: %s", b)
	}
	// A credit id used again for another amount is a conflict, not a silent success (R4).
	do(t, srv, "POST", "/admin/accounts/1/credit", token, `{"amount_micro_usd":5,"id":"c1"}`)
	if code, _ := do(t, srv, "POST", "/admin/accounts/1/credit", token, `{"amount_micro_usd":6,"id":"c1"}`); code != 409 {
		t.Errorf("reused credit id: %d, want 409", code)
	}
}

// With the store unreachable every call answers 500 "store error" and says nothing about the database.
func TestStoreDownAnswers500(t *testing.T) {
	srv, st, _ := setup(t)
	st.Close()
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/admin/accounts", `{"name":"a"}`},
		{"GET", "/admin/accounts", ``},
		{"POST", "/admin/accounts/1/credit", `{"amount_micro_usd":1}`},
		{"POST", "/admin/keys", `{"account_id":1}`},
		{"GET", "/admin/keys", ``},
		{"POST", "/admin/keys/1/revoke", ``},
		{"POST", "/admin/prices", `{"model":"m","input":1,"cached":0,"output":1,"max_output":1}`},
		{"GET", "/admin/audit", ``},
	} {
		code, body := do(t, srv, c.method, c.path, token, c.body)
		if code != 500 || !strings.Contains(body, "store error") || strings.Contains(body, "pool") {
			t.Errorf("%s %s: %d %s", c.method, c.path, code, body)
		}
	}
}

// BUG-84: budget.cost assumes a price of at most 1e10 micro-dollars per million tokens ("checked by the store")
// so that price × 10 million tokens cannot overflow; nothing checked it. A larger price is refused.
func TestBUG84APriceAboveTheBoundIsRefused(t *testing.T) {
	srv, _, _ := setup(t)
	for _, f := range []string{"input", "cached", "output"} {
		p := map[string]any{"model": "m-" + f, "input": 1, "cached": 0, "output": 1, "max_output": 10}
		p[f] = int64(10_000_000_001)
		b, _ := json.Marshal(p)
		if code, body := do(t, srv, "POST", "/admin/prices", token, string(b)); code != 400 {
			t.Errorf("%s above 1e10: %d %s", f, code, body)
		}
	}
	if code, body := do(t, srv, "POST", "/admin/prices", token, `{"model":"m","input":10000000000,"cached":10000000000,"output":10000000000,"max_output":10}`); code != 201 {
		t.Errorf("the bound itself: %d %s", code, body)
	}
}
