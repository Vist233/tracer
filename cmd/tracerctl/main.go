// Command tracerctl is a client of the admin API (D-33): the same operations an agent makes over HTTP.
//
//	TRACER_ADMIN_TOKEN=... tracerctl [-addr 127.0.0.1:8081] COMMAND
//
//	account add NAME [owner]         key add ACCOUNT_ID [NAME] [-models a,b] [-channels c] [-limits JSON] [-expires RFC3339]
//	account list                     key list [ACCOUNT_ID]
//	account credit ID MICRO_USD [-id ID] [NOTE]    account debit ID MICRO_USD [-id ID] [NOTE]
//	account entries ID [-limit N] [-before ENTRY_ID]
//	price add MODEL IN CACHED OUT MAX_OUTPUT    key revoke KEY_ID
//	price list                       usage [-account ID] [-since RFC3339]
//	channels                         audit [N]
//	journal read [-key-file F] SEGMENT...   (local files; the key from -key-file or TRACER_JOURNAL_KEY)
//
// Prices are micro-dollars per million tokens. The answer is printed as JSON; a new key is printed once.
package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Vist233/tracer/internal/journal"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "journal" { // local files, no admin API
		if err := journalCmd(os.Args[2:], os.Getenv, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "tracerctl:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(os.Args[1:], os.Getenv("TRACER_ADMIN_TOKEN"), os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "tracerctl:", err)
		os.Exit(1)
	}
}

// run does one command; separate from main for the tests.
func run(args []string, token string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("tracerctl", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:8081", "admin listener")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if token == "" {
		return errors.New("TRACER_ADMIN_TOKEN is not set")
	}
	method, path, body, note, err := request(fs.Args())
	if err != nil {
		return err
	}
	if note != "" {
		fmt.Fprintln(errOut, note)
	}
	req, err := http.NewRequest(method, "http://"+*addr+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, b, "", "  ") == nil {
		b = pretty.Bytes()
	}
	fmt.Fprintln(out, strings.TrimSpace(string(b)))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s", resp.Status)
	}
	return nil
}

// request turns a command into a call of the admin API. note, when non-empty, is printed to stderr before
// sending (so a generated credit id is known even if the call times out, R3).
func request(a []string) (method, path string, body []byte, note string, err error) {
	at := func(i int) string {
		if i < len(a) {
			return a[i]
		}
		return ""
	}
	num := func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	enc := func(v any) []byte { b, _ := json.Marshal(v); return b }
	switch at(0) + " " + at(1) {
	case "account add":
		if at(2) == "" || len(a) > 4 || (len(a) == 4 && a[3] != "owner") {
			return "", "", nil, "", errors.New("account add NAME [owner]")
		}
		return "POST", "/admin/accounts", enc(map[string]any{"name": at(2), "owner": at(3) == "owner"}), "", nil
	case "account list":
		return "GET", "/admin/accounts", nil, "", nil
	case "account credit", "account debit":
		kind := at(1)
		amount, err := num(at(3))
		if _, err2 := num(at(2)); err != nil || err2 != nil {
			return "", "", nil, "", fmt.Errorf("account %s ACCOUNT_ID MICRO_USD [-id ID] [NOTE]", kind)
		}
		fs := flag.NewFlagSet("account "+kind, flag.ContinueOnError)
		id := fs.String("id", "", "idempotency id (generated if omitted)")
		words, err := parse(fs, a[min(4, len(a)):])
		if err != nil {
			return "", "", nil, "", err
		}
		cid := *id
		if cid == "" {
			var b [12]byte
			if _, err := rand.Read(b[:]); err != nil {
				return "", "", nil, "", err
			}
			cid = hex.EncodeToString(b[:])
		}
		return "POST", "/admin/accounts/" + at(2) + "/" + kind,
			enc(map[string]any{"amount_micro_usd": amount, "id": cid, "note": strings.Join(words, " ")}),
			kind + " id: " + cid, nil
	case "account entries":
		if _, err := num(at(2)); err != nil {
			return "", "", nil, "", errors.New("account entries ACCOUNT_ID [-limit N] [-before ENTRY_ID]")
		}
		fs := flag.NewFlagSet("account entries", flag.ContinueOnError)
		limit := fs.String("limit", "", "entries per page (default 100, at most 1000)")
		before := fs.String("before", "", "entries older than this entry id (the next page)")
		if words, err := parse(fs, a[3:]); err != nil || len(words) > 0 {
			return "", "", nil, "", errors.New("account entries ACCOUNT_ID [-limit N] [-before ENTRY_ID]")
		}
		return "GET", "/admin/accounts/" + at(2) + "/entries" + query("limit", *limit, "before", *before), nil, "", nil
	case "price list":
		return "GET", "/admin/prices", nil, "", nil
	case "key add":
		id, err := num(at(2))
		if err != nil {
			return "", "", nil, "", errors.New("key add ACCOUNT_ID [NAME] [-models a,b] [-channels c] [-limits JSON] [-expires RFC3339]")
		}
		fs := flag.NewFlagSet("key add", flag.ContinueOnError)
		models := fs.String("models", "", "comma separated; empty: every model")
		channels := fs.String("channels", "", "granted plan channels, comma separated")
		limits := fs.String("limits", "", "JSON object")
		expires := fs.String("expires", "", "RFC 3339 time")
		words, err := parse(fs, a[3:])
		if err != nil {
			return "", "", nil, "", err
		}
		if len(words) > 1 {
			return "", "", nil, "", fmt.Errorf("key add takes one NAME, got %q", words)
		}
		name := strings.Join(words, "")
		in := map[string]any{"account_id": id, "name": name, "models": split(*models), "channels": split(*channels)}
		if *limits != "" {
			if !json.Valid([]byte(*limits)) {
				return "", "", nil, "", errors.New("-limits must be JSON")
			}
			in["limits"] = json.RawMessage(*limits)
		}
		if *expires != "" {
			t, err := time.Parse(time.RFC3339, *expires)
			if err != nil {
				return "", "", nil, "", fmt.Errorf("-expires: %w", err)
			}
			in["expires_at"] = t
		}
		return "POST", "/admin/keys", enc(in), "", nil
	case "user add":
		const use = "user add NAME [-credit MICRO_USD] [-rpm N] [-tpm N] [-concurrency N] [-models a,b] [-channels c] [-key-name NAME] [-expires RFC3339] [-owner]"
		if at(2) == "" || strings.HasPrefix(at(2), "-") {
			return "", "", nil, "", errors.New(use)
		}
		fs := flag.NewFlagSet("user add", flag.ContinueOnError)
		credit := fs.Int64("credit", 0, "opening balance in micro-dollars")
		rpm := fs.Int64("rpm", 0, "requests per minute (0: no limit)")
		tpm := fs.Int64("tpm", 0, "tokens per minute (0: no limit)")
		conc := fs.Int64("concurrency", 0, "requests open at once (0: no limit)")
		models := fs.String("models", "", "comma separated; empty: every model")
		channels := fs.String("channels", "", "granted plan channels, comma separated")
		keyName := fs.String("key-name", "", "the key's name")
		expires := fs.String("expires", "", "RFC 3339 time")
		owner := fs.Bool("owner", false, "the owner's account")
		words, err := parse(fs, a[3:])
		if err != nil {
			return "", "", nil, "", err
		}
		if len(words) > 0 {
			return "", "", nil, "", errors.New(use)
		}
		limits := map[string]int64{}
		for k, v := range map[string]int64{"rpm": *rpm, "tpm": *tpm, "concurrency": *conc} {
			if v != 0 {
				limits[k] = v
			}
		}
		in := map[string]any{"name": at(2), "owner": *owner, "credit_micro_usd": *credit, "key_name": *keyName,
			"limits": limits, "models": split(*models), "channels": split(*channels)}
		if *expires != "" {
			t, err := time.Parse(time.RFC3339, *expires)
			if err != nil {
				return "", "", nil, "", fmt.Errorf("-expires: %w", err)
			}
			in["expires_at"] = t
		}
		return "POST", "/admin/users", enc(in), "", nil
	case "key list":
		if at(2) != "" {
			if _, err := num(at(2)); err != nil {
				return "", "", nil, "", errors.New("key list [ACCOUNT_ID]")
			}
			return "GET", "/admin/keys?account_id=" + at(2), nil, "", nil
		}
		return "GET", "/admin/keys", nil, "", nil
	case "key revoke":
		if _, err := num(at(2)); err != nil {
			return "", "", nil, "", errors.New("key revoke KEY_ID")
		}
		return "POST", "/admin/keys/" + at(2) + "/revoke", nil, "", nil
	case "price add":
		var v [4]int64
		for i := range v {
			if v[i], err = num(at(3 + i)); err != nil || at(2) == "" {
				return "", "", nil, "", errors.New("price add MODEL IN CACHED OUT MAX_OUTPUT (micro-dollars per million tokens)")
			}
		}
		return "POST", "/admin/prices", enc(map[string]any{"model": at(2), "input": v[0], "cached": v[1], "output": v[2], "max_output": v[3]}), "", nil
	}
	switch at(0) {
	case "usage":
		fs := flag.NewFlagSet("usage", flag.ContinueOnError)
		account := fs.String("account", "", "one account (default every account)")
		since := fs.String("since", "", "RFC 3339 time (default ever)")
		if words, err := parse(fs, a[1:]); err != nil || len(words) > 0 {
			return "", "", nil, "", errors.New("usage [-account ID] [-since RFC3339]")
		}
		return "GET", "/admin/usage" + query("account", *account, "since", *since), nil, "", nil
	case "channels":
		return "GET", "/admin/channels", nil, "", nil
	}
	if at(0) == "audit" {
		if len(a) > 2 {
			return "", "", nil, "", errors.New("audit [N]")
		}
		n := "100"
		if at(1) != "" {
			if v, err := num(at(1)); err != nil || v < 1 {
				return "", "", nil, "", errors.New("audit [N]")
			}
			n = at(1)
		}
		return "GET", "/admin/audit?limit=" + n, nil, "", nil
	}
	return "", "", nil, "", errors.New("commands: account add|list|credit|debit|entries, key add|list|revoke, price add|list, usage, channels, audit")
}

// parse reads flags wherever they are among the words and returns the words: the standard parser stops at
// the first word, so a flag after it was taken as a word (BUG-45).
func parse(fs *flag.FlagSet, args []string) (words []string, err error) {
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return words, nil
		}
		words, args = append(words, fs.Arg(0)), fs.Args()[1:]
	}
}

// query encodes name/value pairs, leaving out empty values ("" when none is left).
func query(pairs ...string) string {
	v := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			v.Set(pairs[i], pairs[i+1])
		}
	}
	if len(v) == 0 {
		return ""
	}
	return "?" + v.Encode()
}

func split(s string) []string {
	if s == "" {
		return []string{}
	}
	return strings.Split(s, ",")
}

// journalCmd reads journal segments and prints their records as JSON lines, for replay and analysis.
func journalCmd(args []string, getenv func(string) string, out, errOut io.Writer) error {
	if len(args) == 0 || args[0] != "read" {
		return errors.New("usage: journal read [-key-file F] SEGMENT")
	}
	fs := flag.NewFlagSet("journal read", flag.ContinueOnError)
	keyFile := fs.String("key-file", "", "file with the key (64 hex digits); default: TRACER_JOURNAL_KEY")
	files, err := parse(fs, args[1:])
	if err != nil {
		return err
	}
	text := getenv("TRACER_JOURNAL_KEY")
	if *keyFile != "" {
		b, err := os.ReadFile(*keyFile)
		if err != nil {
			return err
		}
		text = string(b)
	}
	key, err := hex.DecodeString(strings.TrimSpace(text))
	if err != nil || len(key) != 32 {
		return errors.New("the journal key must be 64 hex digits (-key-file or TRACER_JOURNAL_KEY)")
	}
	if len(files) == 0 {
		return errors.New("no segment named")
	}
	w := bufio.NewWriter(out)
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		torn, err := journal.Read(f, key, func(rec []byte) error {
			if _, err := w.Write(rec); err != nil {
				return err
			}
			return w.WriteByte('\n')
		})
		f.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if torn {
			fmt.Fprintf(errOut, "%s: the last frame was torn (a crash while writing); the records before it are printed\n", name)
		}
	}
	return w.Flush()
}
