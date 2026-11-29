package main

import (
	"fmt"
	"testing"
	"time"
)

// A user the admin registered with money and no other limit: served while the money lasts, refused with 402
// when it is gone; no rate or concurrency limit gets in the way.
func TestARegisteredUserIsLimitedOnlyByMoneyWithTheDatabase(t *testing.T) {
	url, db := pgSchema(t)
	up := fakeUpstream(t, 0, 2)
	g := start(t, up.URL, withStore(url))
	adm := adminAPI(t, g.admin)
	if code, v := adm("POST", "/admin/prices", `{"model":"qwen3.6","input":0,"cached":0,"output":1000000,"max_output":2}`); code != 201 {
		t.Fatalf("price: %d %v", code, v)
	}
	code, v := adm("POST", "/admin/users", fmt.Sprintf(`{"name":"payer","credit_micro_usd":%d}`, 40)) // 20 requests of 2 µ$
	key, _ := v["key"].(string)
	if code != 201 || key == "" {
		t.Fatalf("register: %d %v", code, v)
	}
	time.Sleep(1200 * time.Millisecond) // the next key reload
	ok, refused := 0, 0
	for range 30 {
		switch c := paid(g.public, key); c {
		case 200:
			ok++
		case 402:
			refused++
		default:
			t.Fatalf("status %d", c)
		}
	}
	time.Sleep(1500 * time.Millisecond) // the last flush
	if balance, _, _, _ := totals(t, db); ok != 20 || refused != 10 || balance != 0 {
		t.Fatalf("answered %d, refused %d, balance %d: money for exactly 20", ok, refused, balance)
	}
}
