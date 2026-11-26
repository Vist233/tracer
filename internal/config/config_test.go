package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func noEnv(string) string { return "" }

func TestDefaultsAreValidAndDeriveBodyLimit(t *testing.T) {
	cfg, err := Load("", noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(1_000_000 * BytesPerTokenBound); cfg.Limits.MaxBodyBytes != want {
		t.Fatalf("MaxBodyBytes = %d, want %d", cfg.Limits.MaxBodyBytes, want)
	}
}

func TestExampleConfigLoads(t *testing.T) {
	env := func(k string) string {
		if k == "COMMANDCODE_API_KEY" {
			return "test-key"
		}
		return ""
	}
	cfg, err := Load(filepath.Join("..", "..", "configs", "tracer.example.json"), env)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Channels[0].APIKey != "test-key" {
		t.Fatal("secret not read from the environment")
	}
}

func TestSecretNeverSerialized(t *testing.T) {
	cfg := Default()
	cfg.Channels = []Channel{{ID: "a", APIKey: "very-secret"}}
	b, _ := json.Marshal(cfg)
	if strings.Contains(string(b), "very-secret") {
		t.Fatal("secret appears in the JSON form")
	}
}

func TestInvalidConfigs(t *testing.T) {
	cases := []struct {
		name, json, wantField string
	}{
		{"unknown field", `{"limits":{"max_body":1}}`, "unknown field"},
		{"removed setting", `{"timeouts":{"drain":"1s"}}`, "unknown field"},
		{"bad duration", `{"test_timeouts":{"drain":"soon"}}`, `invalid duration "soon"`},
		{"test timeouts in public", `{"test_timeouts":{"drain":"1s"}}`, "test_timeouts"},
		{"admin exposed", `{"listen":{"admin":"0.0.0.0:8081"}}`, "listen.admin"},
		{"ops exposed", `{"listen":{"ops":":9090"}}`, "listen.ops"},
		{"no port", `{"listen":{"public":"localhost"}}`, "listen.public"},
		{"idle gap over cloudflare", `{"listen":{"public":"127.0.0.1:1"},"test_timeouts":{"idle_gap":"100s"}}`, "timeouts.idle_gap"},
		{"negative timeout", `{"listen":{"public":"127.0.0.1:1"},"test_timeouts":{"client_write":"-1s"}}`, "timeouts.client_write"},
		{"negative key reload", `{"listen":{"public":"127.0.0.1:1"},"test_timeouts":{"key_reload":"-1s"}}`, "timeouts.key_reload"},
		{"tiny key reload", `{"listen":{"public":"127.0.0.1:1"},"test_timeouts":{"key_reload":"100ms"}}`, "timeouts.key_reload"},
		{"budget below one body", `{"limits":{"max_context_tokens":1000,"body_budget_bytes":999}}`, "limits.body_budget_bytes"},
		{"bad cidr", `{"trusted_proxies":["1.2.3.4"]}`, "trusted_proxies[0]"},
		{"trailing data", `{} {}`, "unexpected data"},
		{"trailing brace", `{}}`, "unexpected data"},   // BUG-80
		{"trailing bracket", `{}]`, "unexpected data"}, // BUG-80
		{"trailing word", `{} x`, "unexpected data"},
		{"bad url", `{"channels":[{"id":"a","base_url":"ftp://x","profile":"openai","models":{"m":"u"}}]}`, "channels[0].base_url"},
		{"credentials in url", `{"channels":[{"id":"a","base_url":"http://u:p@x","profile":"openai","models":{"m":"u"}}]}`, "channels[0].base_url"},
		{"missing secret", `{"channels":[{"id":"a","base_url":"http://x","key_env":"NOPE","profile":"openai","models":{"m":"u"}}]}`, "channels[0].key_env"},
		{"no profile", `{"channels":[{"id":"a","base_url":"http://x","models":{"m":"u"}}]}`, "channels[0].profile"},
		{"no models", `{"channels":[{"id":"a","base_url":"http://x","profile":"openai"}]}`, "channels[0].models"},
		{"empty upstream model", `{"channels":[{"id":"a","base_url":"http://x","profile":"openai","models":{"m":""}}]}`, "channels[0].models"},
		{"bad id", `{"channels":[{"id":"A b","base_url":"http://x","profile":"openai","models":{"m":"u"}}]}`, "channels[0].id"},
		{"duplicate id", `{"channels":[{"id":"a","base_url":"http://x","profile":"openai","models":{"m":"u"}},{"id":"a","base_url":"http://x","profile":"openai","models":{"m":"u"}}]}`, "used twice"},
		{"bad access", `{"channels":[{"id":"a","base_url":"http://x","profile":"openai","models":{"m":"u"},"access":"x"}]}`, "channels[0].access"},
		{"a key behind an open address", `{"listen":{"public":":8080"},"channels":[{"id":"a","base_url":"http://x","profile":"openai","models":{"m":"u"},"key_env":"K"}]}`, "channels[0].key_env: a channel with a key"},
		{"plan channel in public", `{"channels":[{"id":"a","base_url":"http://x","profile":"openai","models":{"m":"u"},"access":"granted"}]}`, "channels[0].access"},
		{"route to nowhere", `{"routing":{"m":["z"]}}`, "unknown channel"},
		{"empty route", `{"routing":{"m":[]}}`, "at least one"},
		{"route twice", `{"channels":[{"id":"a","base_url":"http://x","profile":"openai","models":{"m":"u"}}],"routing":{"m":["a","a"]}}`, "listed twice"},
		{"route without model id", `{"channels":[{"id":"a","base_url":"http://x","profile":"openai","models":{"m":"u"}}],"routing":{"other":["a"]}}`, "no model id"},
	}
	dir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, "c.json")
			if err := os.WriteFile(p, []byte(tc.json), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(p, noEnv)
			if err == nil || !strings.Contains(err.Error(), tc.wantField) {
				t.Fatalf("err = %v, want mention of %q", err, tc.wantField)
			}
		})
	}
}

func TestAllErrorsReportedAtOnce(t *testing.T) {
	cfg := Default()
	cfg.Limits.MaxOpenRequests = 0
	cfg.Timeouts.Drain = D(-time.Second)
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "max_open_requests") || !strings.Contains(err.Error(), "drain") {
		t.Fatalf("err = %v", err)
	}
}

// A3 launch gate (D-51): a public address with upstream keys or granted channels is allowed once client keys
// are configured (store.postgres_env set and non-empty), and refused without them.
func TestLaunchGateAllowsPublicWithStore(t *testing.T) {
	dir := t.TempDir()
	env := func(k string) string {
		switch k {
		case "K":
			return "upstream-secret"
		case "PG":
			return "postgres://postgres@127.0.0.1:5432/tracer?sslmode=disable"
		}
		return ""
	}
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	withStore := write("ok.json", `{
		"listen":{"public":":8080"},
		"store":{"postgres_env":"PG","instance":"gw1"},
		"channels":[{"id":"a","base_url":"https://api.example.com","key_env":"K","profile":"openai","models":{"m":"u"},"access":"granted"}],
		"routing":{"m":["a"]}
	}`)
	if _, err := Load(withStore, env); err != nil {
		t.Fatalf("public listener with store refused: %v", err)
	}
	if _, err := Load(withStore, func(k string) string {
		if k == "K" {
			return "upstream-secret"
		}
		return ""
	}); err == nil || !strings.Contains(err.Error(), "store.postgres_env") {
		t.Fatalf("empty postgres_env accepted: %v", err)
	}
	noStore := write("no-store.json", `{
		"listen":{"public":":8080"},
		"channels":[{"id":"a","base_url":"https://api.example.com","key_env":"K","profile":"openai","models":{"m":"u"},"access":"granted"}],
		"routing":{"m":["a"]}
	}`)
	err := func() error { _, err := Load(noStore, env); return err }()
	if err == nil || !strings.Contains(err.Error(), "channels[0].key_env") || !strings.Contains(err.Error(), "channels[0].access") {
		t.Fatalf("public listener without store: %v", err)
	}
}

// The settings an owner can write. A new one needs a decision (allocation.md §6), so this list must
// be changed on purpose.
func TestSettingsAreFew(t *testing.T) {
	cfg := Default()
	cfg.Channels = []Channel{{ID: "a", BaseURL: "http://x", APIKeyEnv: "K", Profile: json.RawMessage(`"p"`), Models: map[string]string{"m": "u"}, Access: AccessAll}}
	cfg.Routing = map[string][]string{"m": {"a"}}
	b, _ := json.Marshal(cfg)
	var v map[string]any
	_ = json.Unmarshal(b, &v)
	n := 0
	var walk func(v any, path string)
	walk = func(v any, path string) {
		switch x := v.(type) {
		case map[string]any:
			if path == "/routing" || strings.HasSuffix(path, "/models") {
				n++
				return
			}
			for k, e := range x {
				walk(e, path+"/"+k)
			}
		case []any:
			for _, e := range x {
				walk(e, path)
			}
		default:
			n++
		}
	}
	walk(v, "")
	if n != 19 { // 15, then store.postgres_env, store.instance, store.admin_token_env (D-58), store.redis_env (D-62)
		t.Fatalf("%d settings, the list has 19: %s", n, b)
	}
}
