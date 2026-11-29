package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/journal"
)

// Each command becomes the right call of the admin API.
func TestCommands(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		got = append(got, r.Method+" "+r.URL.RequestURI()+" "+string(b))
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	for _, c := range []struct {
		args string
		want string
	}{
		{"account add alice owner", `POST /admin/accounts {"name":"alice","owner":true}`},
		{"account list", `GET /admin/accounts `},
		{"account credit 1 5000000 -id c1 first top up", `POST /admin/accounts/1/credit {"amount_micro_usd":5000000,"id":"c1","note":"first top up"}`},
		// Flags may come after the words too: a flag after them was read as words, so the id was lost (BUG-45).
		{"account credit 1 5000000 first top up -id c2", `POST /admin/accounts/1/credit {"amount_micro_usd":5000000,"id":"c2","note":"first top up"}`},
		{"key add 1 -models qwen3.6 agent", `POST /admin/keys {"account_id":1,"channels":[],"models":["qwen3.6"],"name":"agent"}`},
		{"key add 1 agent -models qwen3.6 -limits {\"rpm\":60}", `POST /admin/keys {"account_id":1,"channels":[],"limits":{"rpm":60},"models":["qwen3.6"],"name":"agent"}`},
		{"key list 1", `GET /admin/keys?account_id=1 `},
		{"key revoke 7", `POST /admin/keys/7/revoke `},
		{"price add qwen3.6 300000 30000 1200000 4096", `POST /admin/prices {"cached":30000,"input":300000,"max_output":4096,"model":"qwen3.6","output":1200000}`},
		{"audit 5", `GET /admin/audit?limit=5 `},
		{"account debit 1 300 -id d1 refund", `POST /admin/accounts/1/debit {"amount_micro_usd":300,"id":"d1","note":"refund"}`},
		{"account entries 1", `GET /admin/accounts/1/entries `},
		{"account entries 1 -limit 10 -before 42", `GET /admin/accounts/1/entries?before=42&limit=10 `},
		{"price list", `GET /admin/prices `},
		{"usage", `GET /admin/usage `},
		{"usage -account 2 -since 2026-11-26T00:00:00+08:00", `GET /admin/usage?account=2&since=2026-11-26T00%3A00%3A00%2B08%3A00 `},
		{"channels", `GET /admin/channels `},
		// a user with money only: no limits
		{"user add bob -credit 5000000", `POST /admin/users {"channels":[],"credit_micro_usd":5000000,"key_name":"","limits":{},"models":[],"name":"bob","owner":false}`},
		{"user add carol -rpm 60 -tpm 100000 -concurrency 5 -models m -key-name laptop", `POST /admin/users {"channels":[],"credit_micro_usd":0,"key_name":"laptop","limits":{"concurrency":5,"rpm":60,"tpm":100000},"models":["m"],"name":"carol","owner":false}`},
	} {
		got = nil
		var out bytes.Buffer
		if err := run(append([]string{"-addr", addr}, strings.Fields(c.args)...), "tok", &out, io.Discard); err != nil {
			t.Fatalf("%s: %v", c.args, err)
		}
		if len(got) != 1 || got[0] != c.want {
			t.Fatalf("%s:\n got %v\nwant %s", c.args, got, c.want)
		}
		var v map[string]any
		if json.Unmarshal(out.Bytes(), &v) != nil {
			t.Fatalf("%s: output %q", c.args, out.String())
		}
	}
	for _, bad := range []string{"", "account add", "key add x", "key revoke", "price add m 1 2", "frobnicate",
		"account debit 1", "account debit x 5", "user add", "user add -credit 5", "user add bob extra", "user add bob -expires tomorrow", "account entries", "account entries 1 extra", "usage extra", "usage -x 1"} {
		if err := run(append([]string{"-addr", addr}, strings.Fields(bad)...), "tok", io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if err := run([]string{"-addr", addr, "account", "list"}, "", io.Discard, io.Discard); err == nil {
		t.Error("no token accepted")
	}
	if err := run([]string{"-addr", addr, "account", "list"}, "wrong", io.Discard, io.Discard); err == nil {
		t.Error("a 401 was not an error")
	}
}

// R3: account credit must always send an idempotency id (generated if -id is omitted) and print it before the
// call so a retry after a client timeout never credits twice.
func TestR3AccountCreditSendsID(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body = nil
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	var out, errOut bytes.Buffer
	if err := run([]string{"-addr", addr, "account", "credit", "1", "500", "top", "up"}, "tok", &out, &errOut); err != nil {
		t.Fatal(err)
	}
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatalf("generated credit sent no id: %v", body)
	}
	if !strings.Contains(errOut.String(), id) {
		t.Fatalf("stderr did not print generated id %q: %q", id, errOut.String())
	}
	errOut.Reset()
	if err := run([]string{"-addr", addr, "account", "credit", "1", "500", "-id", "ord-7", "top", "up"}, "tok", &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if body["id"] != "ord-7" || body["note"] != "top up" {
		t.Fatalf("explicit -id: %v", body)
	}
	if !strings.Contains(errOut.String(), "ord-7") {
		t.Fatalf("stderr did not print explicit id: %q", errOut.String())
	}
}

// A debit, like a credit, always sends an id and prints it first (R3).
func TestAccountDebitSendsID(t *testing.T) {
	_, _, body, note, err := request(strings.Fields("account debit 1 500 fix"))
	var v map[string]any
	if err != nil || json.Unmarshal(body, &v) != nil {
		t.Fatal(err)
	}
	if id, _ := v["id"].(string); id == "" || note != "debit id: "+id || v["note"] != "fix" {
		t.Fatalf("body %v, note %q", v, note)
	}
}

// BUG-45: key add takes one name; a second word is refused, not dropped.
func TestBUG45KeyAddRefusesTwoNames(t *testing.T) {
	if _, _, _, _, err := request(strings.Fields("key add 1 agent -models a extra")); err == nil {
		t.Fatal("a second name was accepted")
	}
}

func TestJournalRead(t *testing.T) {
	dir := t.TempDir()
	hexKey := strings.Repeat("0c", 32)
	key, _ := hex.DecodeString(hexKey)
	j, err := journal.New(journal.Options{Dir: dir, Key: key, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	j.Write([]byte(`{"type":"request","id":"a"}`))
	j.Write([]byte(`{"type":"answer","id":"a"}`))
	j.Close(time.Second)
	names, _ := filepath.Glob(filepath.Join(dir, "*.seg"))
	var out, errOut bytes.Buffer
	env := func(n string) string {
		if n == "TRACER_JOURNAL_KEY" {
			return hexKey
		}
		return ""
	}
	if err := journalCmd(append([]string{"read"}, names...), env, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if out.String() != "{\"type\":\"request\",\"id\":\"a\"}\n{\"type\":\"answer\",\"id\":\"a\"}\n" {
		t.Fatalf("printed %q", out.String())
	}
	if err := journalCmd(append([]string{"read"}, names...), func(string) string { return "" }, &out, &errOut); err == nil {
		t.Fatal("read without a key")
	}
	if err := journalCmd([]string{"write"}, env, &out, &errOut); err == nil {
		t.Fatal("an unknown journal command was accepted")
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, io.ErrShortWrite }

// BUG-92: journal read must accept -key-file after the segment path (like BUG-45), surface write/flush errors,
// audit must validate its numeric limit, and account add must reject unknown extra arguments.
func TestBUG92TracerctlPeripheralValidation(t *testing.T) {
	dir := t.TempDir()
	hexKey := strings.Repeat("0d", 32)
	key, _ := hex.DecodeString(hexKey)
	keyFile := filepath.Join(dir, "j.key")
	if err := os.WriteFile(keyFile, []byte(hexKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	j, err := journal.New(journal.Options{Dir: dir, Key: key, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	j.Write([]byte(`{"type":"request","id":"x"}`))
	j.Close(time.Second)
	names, _ := filepath.Glob(filepath.Join(dir, "*.seg"))

	// Flag after positional segment argument.
	var out, errOut bytes.Buffer
	if err := journalCmd([]string{"read", names[0], "-key-file", keyFile}, func(string) string { return "" }, &out, &errOut); err != nil {
		t.Fatalf("journal read with trailing -key-file failed: %v", err)
	}
	if !strings.Contains(out.String(), `"id":"x"`) {
		t.Fatalf("unexpected output %q", out.String())
	}
	// Write/flush error must not exit nil.
	if err := journalCmd([]string{"read", "-key-file", keyFile, names[0]}, func(string) string { return "" }, failWriter{}, &errOut); err == nil {
		t.Fatal("journalCmd ignored stdout write/flush error")
	}
	// audit validates numeric limit.
	for _, bad := range []string{"audit abc", "audit 10&foo=bar", "audit 0", "audit -5", "audit 10 extra"} {
		if _, _, _, _, err := request(strings.Fields(bad)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	// account add rejects unknown extra arg (typo for owner).
	for _, bad := range []string{"account add alice ownr", "account add alice owner extra"} {
		if _, _, _, _, err := request(strings.Fields(bad)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestPeripheralCLIEdgeCases(t *testing.T) {
	// Key add flags: expires, channels, invalid limits, invalid expires; key list all; audit default.
	method, path, body, _, err := request(strings.Fields("key add 1 bot -channels c1,c2 -expires 2030-01-02T03:04:05Z"))
	if err != nil || method != "POST" || path != "/admin/keys" || !strings.Contains(string(body), `"channels":["c1","c2"]`) || !strings.Contains(string(body), `"expires_at":"2030-01-02T03:04:05Z"`) {
		t.Fatalf("key add with expires/channels: %s %s %s %v", method, path, body, err)
	}
	if method, path, _, _, err := request(strings.Fields("key list")); err != nil || method != "GET" || path != "/admin/keys" {
		t.Fatalf("key list all: %s %s %v", method, path, err)
	}
	if method, path, _, _, err := request(strings.Fields("audit")); err != nil || method != "GET" || path != "/admin/audit?limit=100" {
		t.Fatalf("audit default: %s %s %v", method, path, err)
	}
	for _, bad := range []string{
		"key add 1 -limits not-json",
		"key add 1 -expires not-a-date",
		"key list abc",
		"key revoke abc",
	} {
		if _, _, _, _, err := request(strings.Fields(bad)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}

	// Journal CLI edge cases: torn frame warning on errOut, missing file, bad key file, no segments.
	dir := t.TempDir()
	hexKey := strings.Repeat("0e", 32)
	key, _ := hex.DecodeString(hexKey)
	j, err := journal.New(journal.Options{Dir: dir, Key: key, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	j.Write([]byte(`{"type":"request","id":"ok1"}`))
	j.Close(time.Second)
	names, _ := filepath.Glob(filepath.Join(dir, "*.seg"))
	f, err := os.OpenFile(names[0], os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte{0, 0, 0, 50, 1, 2, 3, 4, 9}) // truncated trailing frame
	f.Close()

	env := func(n string) string {
		if n == "TRACER_JOURNAL_KEY" {
			return hexKey
		}
		return ""
	}
	var out, errOut bytes.Buffer
	if err := journalCmd([]string{"read", names[0]}, env, &out, &errOut); err != nil {
		t.Fatalf("torn segment read failed: %v", err)
	}
	if !strings.Contains(out.String(), `"id":"ok1"`) || !strings.Contains(errOut.String(), "torn") {
		t.Fatalf("out=%q errOut=%q", out.String(), errOut.String())
	}
	if err := journalCmd([]string{"read"}, env, &out, &errOut); err == nil {
		t.Fatal("journal read without segment accepted")
	}
	if err := journalCmd([]string{"read", filepath.Join(dir, "missing.seg")}, env, &out, &errOut); err == nil {
		t.Fatal("missing segment accepted")
	}
	if err := journalCmd([]string{"read", "-key-file", filepath.Join(dir, "nope.key"), names[0]}, env, &out, &errOut); err == nil {
		t.Fatal("missing key-file accepted")
	}
}
