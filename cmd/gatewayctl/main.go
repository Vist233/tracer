// Command gatewayctl is a client of the admin API (D-33): the same operations an agent makes over HTTP.
//
//	LLMGW_ADMIN_TOKEN=... gatewayctl [-addr 127.0.0.1:8081] COMMAND
//
//	account add NAME [owner]         key add ACCOUNT_ID [NAME] [-models a,b] [-channels c] [-limits JSON] [-expires RFC3339]
//	account list                     key list [ACCOUNT_ID]
//	account credit ID MICRO_USD [-id ID] [NOTE]
//	price add MODEL IN CACHED OUT MAX_OUTPUT    key revoke KEY_ID
//	audit [N]
//
// Prices are micro-dollars per million tokens. The answer is printed as JSON; a new key is printed once.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

func main() {
	if err := run(os.Args[1:], os.Getenv("LLMGW_ADMIN_TOKEN"), os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "gatewayctl:", err)
		os.Exit(1)
	}
}

// run does one command; separate from main for the tests.
func run(args []string, token string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("gatewayctl", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:8081", "admin listener")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if token == "" {
		return errors.New("LLMGW_ADMIN_TOKEN is not set")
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
	b, _ := io.ReadAll(resp.Body)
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
		if at(2) == "" {
			return "", "", nil, "", errors.New("account add NAME [owner]")
		}
		return "POST", "/admin/accounts", enc(map[string]any{"name": at(2), "owner": at(3) == "owner"}), "", nil
	case "account list":
		return "GET", "/admin/accounts", nil, "", nil
	case "account credit":
		amount, err := num(at(3))
		if _, err2 := num(at(2)); err != nil || err2 != nil {
			return "", "", nil, "", errors.New("account credit ACCOUNT_ID MICRO_USD [-id ID] [NOTE]")
		}
		fs := flag.NewFlagSet("account credit", flag.ContinueOnError)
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
		return "POST", "/admin/accounts/" + at(2) + "/credit",
			enc(map[string]any{"amount_micro_usd": amount, "id": cid, "note": strings.Join(words, " ")}),
			"credit id: " + cid, nil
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
	if at(0) == "audit" {
		n := "100"
		if at(1) != "" {
			n = at(1)
		}
		return "GET", "/admin/audit?limit=" + n, nil, "", nil
	}
	return "", "", nil, "", errors.New("commands: account add|list|credit, key add|list|revoke, price add, audit")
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

func split(s string) []string {
	if s == "" {
		return []string{}
	}
	return strings.Split(s, ",")
}
