package admin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// One call registers a user: account, opening balance (with its ledger entry) and key, all chosen by the admin.
// Without limits the key is held back only by money.
func TestRegisterAUser(t *testing.T) {
	srv, _, db := setup(t)
	code, body := do(t, srv, "POST", "/admin/users", token, `{"name":"bob","credit_micro_usd":5000000,"key_name":"laptop"}`)
	var u struct {
		AccountID int64  `json:"account_id"`
		KeyID     int64  `json:"key_id"`
		Balance   int64  `json:"balance_micro_usd"`
		Key       string `json:"key"`
		Prefix    string `json:"prefix"`
	}
	if code != 201 || json.Unmarshal([]byte(body), &u) != nil || u.AccountID == 0 || u.KeyID == 0 || u.Balance != 5000000 ||
		len(u.Key) != 46 || !strings.HasPrefix(u.Key, u.Prefix) {
		t.Fatalf("%d %s", code, body)
	}
	ctx := context.Background()
	var balance, entries int64
	var limits string
	if err := db.QueryRow(ctx, `SELECT balance, (SELECT coalesce(sum(amount),0)::bigint FROM entries WHERE account_id = $1),
		(SELECT limits::text FROM keys WHERE id = $2) FROM accounts WHERE id = $1`, u.AccountID, u.KeyID).Scan(&balance, &entries, &limits); err != nil {
		t.Fatal(err)
	}
	if balance != 5000000 || entries != balance || limits != "{}" {
		t.Fatalf("balance %d entries %d limits %s", balance, entries, limits)
	}
	if code, b := do(t, srv, "GET", "/admin/audit", token, ""); code != 200 || !strings.Contains(b, `"user.register"`) || strings.Contains(b, u.Key) {
		t.Fatalf("audit: %d %s", code, b)
	}

	// Everything else is the admin's choice too.
	code, body = do(t, srv, "POST", "/admin/users", token, `{"name":"carol","limits":{"rpm":60,"tpm":100000,"concurrency":5},"models":["m"],"expires_at":"2030-01-01T00:00:00Z"}`)
	if code != 201 || !strings.Contains(body, `"balance_micro_usd":0`) {
		t.Fatalf("custom: %d %s", code, body)
	}
}

// A refused registration changes nothing: no account without its key, no key without its account.
func TestARefusedRegistrationLeavesNothing(t *testing.T) {
	srv, _, db := setup(t)
	if code, b := do(t, srv, "POST", "/admin/users", token, `{"name":"bob"}`); code != 201 {
		t.Fatalf("%d %s", code, b)
	}
	for _, c := range []struct {
		body string
		code int
	}{
		{`{"name":"bob","credit_micro_usd":1}`, 409}, // the name is taken
		{`{"name":"dave","limits":{"rpm":-1}}`, 400}, // a bad limit
		{`{"name":"dave","limits":{"rmp":60}}`, 400}, // a typo is not "no limit"
		{`{"name":"dave","credit_micro_usd":-5}`, 400},
		{`{"credit_micro_usd":5}`, 400},      // no name
		{`{"name":"dave","balance":5}`, 400}, // unknown field
	} {
		if code, b := do(t, srv, "POST", "/admin/users", token, c.body); code != c.code {
			t.Fatalf("%s: %d %s, want %d", c.body, code, b, c.code)
		}
	}
	var accounts, keys, entries int
	if err := db.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM accounts), (SELECT count(*) FROM keys), (SELECT count(*) FROM entries)`).Scan(&accounts, &keys, &entries); err != nil {
		t.Fatal(err)
	}
	if accounts != 1 || keys != 1 || entries != 0 {
		t.Fatalf("accounts %d keys %d entries %d after refusals", accounts, keys, entries)
	}
	if code, _ := do(t, srv, "POST", "/admin/users", "", `{"name":"eve"}`); code != 401 {
		t.Fatalf("no token: %d", code)
	}
}
