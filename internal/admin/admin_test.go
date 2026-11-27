package admin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	srv := httptest.NewServer(Handler(st, token, nil))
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
		{"POST", "/admin/accounts/1/debit", `{"amount_micro_usd":1}`},
		{"GET", "/admin/accounts/1/entries", ``},
		{"GET", "/admin/usage", ``},
		{"GET", "/admin/usage?account=1", ``},
		{"GET", "/admin/prices", ``},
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

// auditActions is the audit log, newest first, as a list of actions.
func auditActions(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	_, body := do(t, srv, "GET", "/admin/audit", token, "")
	var rows []store.AuditRow
	if err := json.Unmarshal([]byte(body), &rows); err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, r := range rows {
		actions = append(actions, r.Action)
	}
	return strings.Join(actions, ",")
}

func balanceOf(t *testing.T, st *store.Store, account int64) store.Totals {
	t.Helper()
	tot, err := st.TotalsOf(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	if tot.Balance != tot.Entries || tot.Held != tot.Leases {
		t.Fatalf("equations broken: %+v", tot)
	}
	return tot
}

// D-59: a debit takes money away, audited, at most what is free (balance − held), with the credit's id rules.
func TestDebit(t *testing.T) {
	srv, st, _ := setup(t)
	ctx := context.Background()
	do(t, srv, "POST", "/admin/accounts", token, `{"name":"a"}`)
	do(t, srv, "POST", "/admin/accounts/1/credit", token, `{"amount_micro_usd":1000000}`)
	// A process holds a block: a quarter of the free money (D-64), 250,000.
	if g, err := st.Grant(ctx, 1, 100000, 1); err != nil || g.Got != 250000 {
		t.Fatalf("grant %+v %v", g, err)
	}
	for _, c := range []struct {
		body string
		want int
	}{
		{`{"amount_micro_usd":750001,"id":"d0"}`, 400}, // one more than is free
		{`{"amount_micro_usd":0}`, 400},
		{`{"amount_micro_usd":-1}`, 400},
		{`{"amount_micro_usd":1,"x":1}`, 400},
		{`{"amount_micro_usd":300000,"id":"d1","note":"refund"}`, 200},
		{`{"amount_micro_usd":300000,"id":"d1","note":"refund"}`, 200}, // a retry counts once
		{`{"amount_micro_usd":1,"id":"d1"}`, 409},                      // the id again for another amount (R4)
		{`{"amount_micro_usd":450000}`, 200},                           // the rest of the free money
		{`{"amount_micro_usd":1}`, 400},                                // nothing free: the lease is not touched
		{`{"amount_micro_usd":300000,"id":"d1","note":"refund"}`, 200}, // a retry answers the same with nothing free
	} {
		if code, body := do(t, srv, "POST", "/admin/accounts/1/debit", token, c.body); code != c.want {
			t.Errorf("debit %s: %d, want %d (%s)", c.body, code, c.want, body)
		}
	}
	if tot := balanceOf(t, st, 1); tot.Balance != 250000 || tot.Held != 250000 {
		t.Fatalf("after debits: %+v", tot)
	}
	if code, body := do(t, srv, "POST", "/admin/accounts/1/debit", token, `{"amount_micro_usd":1}`); !strings.Contains(body, "only 0 micro-dollars are free") {
		t.Errorf("refusal does not say what is free: %d %s", code, body)
	}
	for path, want := range map[string]int{"/admin/accounts/9/debit": 404, "/admin/accounts/x/debit": 400} {
		if code, _ := do(t, srv, "POST", path, token, `{"amount_micro_usd":1,"id":"d9"}`); code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
	// A credit id and a debit id live apart: "d1" as a credit is a new credit.
	if code, _ := do(t, srv, "POST", "/admin/accounts/1/credit", token, `{"amount_micro_usd":5,"id":"d1"}`); code != 200 {
		t.Errorf("credit with a debit's id: %d", code)
	}
	// Successful writes and retries are audited, refusals are not.
	if got := auditActions(t, srv); got != "account.credit,account.debit,account.debit,account.debit,account.debit,account.credit,account.create" {
		t.Errorf("audit %s", got)
	}
}

// Two debits that each fit alone but not together: exactly one goes through (the account's lock).
func TestDebitsAtOnceNeverTakeMoreThanIsFree(t *testing.T) {
	srv, st, _ := setup(t)
	do(t, srv, "POST", "/admin/accounts", token, `{"name":"a"}`)
	do(t, srv, "POST", "/admin/accounts/1/credit", token, `{"amount_micro_usd":1000}`)
	codes := make(chan int, 8)
	for range 8 {
		go func() {
			code, _ := do(t, srv, "POST", "/admin/accounts/1/debit", token, `{"amount_micro_usd":600}`)
			codes <- code
		}()
	}
	ok := 0
	for range 8 {
		if <-codes == 200 {
			ok++
		}
	}
	if tot := balanceOf(t, st, 1); ok != 1 || tot.Balance != 400 {
		t.Fatalf("%d debits went through, balance %d", ok, tot.Balance)
	}
}

// The ledger of one account, newest first, in pages; usage totals charges per model.
func TestEntriesAndUsage(t *testing.T) {
	srv, st, _ := setup(t)
	ctx := context.Background()
	do(t, srv, "POST", "/admin/accounts", token, `{"name":"a"}`)
	do(t, srv, "POST", "/admin/accounts", token, `{"name":"b"}`)
	do(t, srv, "POST", "/admin/accounts/1/credit", token, `{"amount_micro_usd":1000000,"id":"c1"}`)
	do(t, srv, "POST", "/admin/accounts/2/credit", token, `{"amount_micro_usd":1000000,"id":"c2"}`)
	charge := func(req string, account, amount int64, model string, in, cached, out int64) store.Entry {
		d, _ := json.Marshal(map[string]any{"model": model, "input": in, "cached": cached, "output": out, "source": "upstream"})
		return store.Entry{RequestID: req, AccountID: account, Amount: -amount, Detail: d}
	}
	if _, err := st.Flush(ctx, []store.Entry{
		charge("r1", 1, 100, "m1", 10, 2, 5),
		charge("r2", 1, 200, "m1", 20, 0, 7),
		charge("r3", 1, 50, "m2", 1, 0, 1),
		charge("r4", 2, 999, "m1", 9, 9, 9),
	}, nil); err != nil {
		t.Fatal(err)
	}
	do(t, srv, "POST", "/admin/accounts/1/debit", token, `{"amount_micro_usd":7,"id":"d1","note":"fix"}`)

	page := func(path string) []store.LedgerRow {
		t.Helper()
		code, body := do(t, srv, "GET", path, token, "")
		var rows []store.LedgerRow
		if code != 200 || json.Unmarshal([]byte(body), &rows) != nil {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		return rows
	}
	refs := func(rows []store.LedgerRow) (s []string) {
		for _, r := range rows {
			s = append(s, r.Kind+":"+r.Ref+":"+strconv.FormatInt(r.Amount, 10))
		}
		return s
	}
	all := page("/admin/accounts/1/entries")
	if got := strings.Join(refs(all), " "); got != "debit:debit-d1:-7 charge:r3:-50 charge:r2:-200 charge:r1:-100 credit:credit-c1:1000000" {
		t.Fatalf("ledger %s", got)
	}
	first := page("/admin/accounts/1/entries?limit=2")
	next := page("/admin/accounts/1/entries?limit=2&before=" + strconv.FormatInt(first[1].ID, 10))
	last := page("/admin/accounts/1/entries?limit=2&before=" + strconv.FormatInt(next[1].ID, 10))
	if got := strings.Join(append(append(refs(first), refs(next)...), refs(last)...), " "); got != strings.Join(refs(all), " ") {
		t.Fatalf("pages %s", got)
	}
	if rows := page("/admin/accounts/1/entries?before=" + strconv.FormatInt(all[len(all)-1].ID, 10)); len(rows) != 0 {
		t.Fatalf("before the first entry: %v", rows)
	}
	do(t, srv, "POST", "/admin/accounts", token, `{"name":"empty"}`)
	if code, body := do(t, srv, "GET", "/admin/accounts/3/entries", token, ""); code != 200 || strings.TrimSpace(body) != "[]" {
		t.Fatalf("an account without entries: %d %s", code, body)
	}

	usage := func(path string) string {
		t.Helper()
		code, body := do(t, srv, "GET", path, token, "")
		var rows []store.UsageRow
		if code != 200 || json.Unmarshal([]byte(body), &rows) != nil {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		var s []string
		for _, u := range rows {
			s = append(s, fmt.Sprintf("%s:%d:%d:%d:%d:%d", u.Model, u.Requests, u.Input, u.Cached, u.Output, u.Charged))
		}
		return strings.Join(s, " ")
	}
	if got := usage("/admin/usage?account=1"); got != "m1:2:30:2:12:300 m2:1:1:0:1:50" {
		t.Errorf("usage of 1: %s", got)
	}
	if got := usage("/admin/usage"); got != "m1:3:39:11:21:1299 m2:1:1:0:1:50" {
		t.Errorf("usage of all: %s", got)
	}
	if got := usage("/admin/usage?account=1&since=" + url.QueryEscape(time.Now().Add(time.Hour).Format(time.RFC3339))); got != "" {
		t.Errorf("usage since an hour ahead: %s", got)
	}
	if got := usage("/admin/usage?account=3"); got != "" {
		t.Errorf("usage of an account without charges: %s", got)
	}
	for path, want := range map[string]int{
		"/admin/accounts/9/entries":            404,
		"/admin/accounts/x/entries":            400,
		"/admin/accounts/1/entries?limit=0":    400,
		"/admin/accounts/1/entries?limit=1001": 400,
		"/admin/accounts/1/entries?before=x":   400,
		"/admin/accounts/1/entries?before=0":   400,
		"/admin/usage?account=9":               404,
		"/admin/usage?account=x":               400,
		"/admin/usage?since=yesterday":         400,
	} {
		if code, body := do(t, srv, "GET", path, token, ""); code != want {
			t.Errorf("%s: %d, want %d (%s)", path, code, want, body)
		}
	}
}

// Every price as recorded, each model's newest first, the one in force marked.
func TestPriceList(t *testing.T) {
	srv, _, _ := setup(t)
	if code, body := do(t, srv, "GET", "/admin/prices", token, ""); code != 200 || strings.TrimSpace(body) != "[]" {
		t.Fatalf("no prices: %d %s", code, body)
	}
	for _, p := range []string{
		`{"model":"m1","input":1,"cached":0,"output":2,"max_output":10}`,
		`{"model":"m1","input":3,"cached":1,"output":4,"max_output":20}`,
		`{"model":"m2","input":5,"cached":0,"output":6,"max_output":30}`,
	} {
		if code, body := do(t, srv, "POST", "/admin/prices", token, p); code != 201 {
			t.Fatalf("%s: %d %s", p, code, body)
		}
	}
	code, body := do(t, srv, "GET", "/admin/prices", token, "")
	var rows []store.PriceRow
	if code != 200 || json.Unmarshal([]byte(body), &rows) != nil {
		t.Fatalf("%d %s", code, body)
	}
	var got []string
	for _, p := range rows {
		got = append(got, fmt.Sprintf("%s:%d:%d:%d:%d:%v", p.Model, p.Input, p.Cached, p.Output, p.MaxOutput, p.Current))
	}
	if s := strings.Join(got, " "); s != "m1:3:1:4:20:true m1:1:0:2:10:false m2:5:0:6:30:true" {
		t.Fatalf("prices %s", s)
	}
	if !strings.Contains(body, `"valid_from"`) {
		t.Fatalf("no valid_from: %s", body)
	}
}

// The running channels as the gateway passes them; never more than it passes.
func TestChannels(t *testing.T) {
	srv, _, _ := setup(t)
	if code, body := do(t, srv, "GET", "/admin/channels", token, ""); code != 200 || strings.TrimSpace(body) != "[]" {
		t.Fatalf("no channels: %d %s", code, body)
	}
	until := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	h := Handler(nil, token, func() []Channel {
		return []Channel{{ID: "c1", Models: map[string]string{"m": "up-m"}, Places: []Place{
			{Inflight: 2, Requests: 9},
			{Model: "up-m", Inflight: 2, Requests: 9, RestUntil: &until, Resting: true},
		}}}
	})
	srv2 := httptest.NewServer(h)
	defer srv2.Close()
	code, body := do(t, srv2, "GET", "/admin/channels", token, "")
	want := `[{"id":"c1","granted_only":false,"models":{"m":"up-m"},"places":[{"model":"","inflight":2,"requests":9,"resting":false},{"model":"up-m","inflight":2,"requests":9,"rest_until":"2030-01-02T03:04:05Z","resting":true}]}]`
	if code != 200 || strings.TrimSpace(body) != want {
		t.Fatalf("%d %s", code, body)
	}
	if code, _ := do(t, srv2, "GET", "/admin/channels", "", ""); code != 401 {
		t.Fatalf("without a token: %d", code)
	}
}

// BUG-89 & BUG-90: trailing JSON data in admin request bodies must be refused, and account_id <= 0 on key
// listing/creation must be refused with 400 (not treated as "all accounts").
func TestBUG89And90AdminTrailingJSONAndAccountIDBounds(t *testing.T) {
	srv, _, _ := setup(t)
	do(t, srv, "POST", "/admin/accounts", token, `{"name":"a"}`)
	do(t, srv, "POST", "/admin/keys", token, `{"account_id":1,"name":"k1"}`)
	for _, c := range []struct {
		method, path, body string
		want               int
	}{
		{"POST", "/admin/accounts", `{"name":"b"}{"name":"c"}`, 400},
		{"POST", "/admin/accounts", `{"name":"b"}}`, 400},
		{"POST", "/admin/accounts/1/credit", `{"amount_micro_usd":10}{"amount_micro_usd":999}`, 400},
		{"POST", "/admin/keys", `{"account_id":1}{"account_id":2}`, 400},
		{"POST", "/admin/keys", `{"account_id":-1}`, 400},
		{"GET", "/admin/keys?account_id=0", ``, 400},
		{"GET", "/admin/keys?account_id=-1", ``, 400},
	} {
		if code, body := do(t, srv, c.method, c.path, token, c.body); code != c.want {
			t.Errorf("%s %s %s: %d, want %d (%.100s)", c.method, c.path, c.body, code, c.want, body)
		}
	}
}
