package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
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

// invalidConfigs is one bad value per setting where a bad value exists; TestEverySettingHasAnInvalidCase
// ties it to the settings list, so a new setting cannot arrive without its check (R10, BUG-94, BUG-97).
// noInvalidValue lists settings for which every value of the right JSON type is valid, with why.
var noInvalidValue = map[string]string{
	"/journal/dir":     "any path; opening it is the journal's start-up error, and empty turns the journal off",
	"/request_log/dir": "any path; opening it is the request log's start-up error, and empty turns the log off",
}

var invalidConfigs = []struct {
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
	{"negative prefill rate", `{"timeouts":{"prefill_tokens_per_second":-1}}`, "prefill_tokens_per_second"},
	{"negative upstream header wait", `{"timeouts":{"upstream_header":"-1s"}}`, "timeouts.upstream_header"},
	{"negative first token wait", `{"timeouts":{"first_token":"-1s"}}`, "timeouts.first_token"},
	{"keep-alive after the idle cut", `{"timeouts":{"keep_alive_after":"200s"}}`, "timeouts.keep_alive_after"},
	{"no open requests", `{"limits":{"max_open_requests":0}}`, "limits.max_open_requests"},
	{"negative scheduler delay", `{"limits":{"max_sched_delay":"-1s"}}`, "limits.max_sched_delay"},
	{"queue wait too long", `{"queue":{"max_wait":"11m"}}`, "queue"},
	{"queue per key zero", `{"queue":{"max_wait":"1s","per_key":0}}`, "queue"},
	{"queue per model below per key", `{"queue":{"max_wait":"1s","per_key":8,"per_model":2}}`, "queue"},
	{"journal keep days negative", `{"journal":{"dir":"/j","keep_days":-1}}`, "journal.keep_days"},
	{"journal queue zero", `{"journal":{"dir":"/j","queue_bytes":0}}`, "journal.queue_bytes"},
	{"journal sync zero", `{"journal":{"dir":"/j","sync_every":"0s"}}`, "journal.sync_every"},
	{"journal key file missing", `{"journal":{"dir":"/j","key_file":"/nonexistent/key"}}`, "journal.key_file"},
	{"store variable empty", `{"store":{"postgres_env":"NOPE","instance":"a"}}`, "store.postgres_env"},
	{"store without instance", `{"store":{"postgres_env":"NOPE"}}`, "store.instance"},
	{"admin token variable empty", `{"store":{"postgres_env":"NOPE","instance":"a","admin_token_env":"NOPE2"}}`, "store.admin_token_env"},
	{"redis without postgres", `{"store":{"redis_env":"NOPE"}}`, "store.redis_env"},
}

func TestInvalidConfigs(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range invalidConfigs {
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

// The settings an owner can write. A new one needs a decision, so this list must
// be changed on purpose.
func TestSettingsAreFew(t *testing.T) {
	if n := len(settingPaths()); n != 33 { // 15, store (4: D-58, D-62), journal (6), queue (3: D-60), max_sched_delay (BUG-87), timeouts (4: BUG-97, prefill)
		t.Fatalf("%d settings, the list has 33: %v", n, settingPaths())
	}
}

// settingPaths lists every setting an owner can write, as slash paths (/limits/max_body_bytes).
func settingPaths() []string {
	cfg := Default()
	cfg.Channels = []Channel{{ID: "a", BaseURL: "http://x", APIKeyEnv: "K", Profile: json.RawMessage(`"p"`), Models: map[string]string{"m": "u"}, Access: AccessAll}}
	cfg.Routing = map[string][]string{"m": {"a"}}
	b, _ := json.Marshal(cfg)
	var v map[string]any
	_ = json.Unmarshal(b, &v)
	var paths []string
	var walk func(v any, path string)
	walk = func(v any, path string) {
		switch x := v.(type) {
		case map[string]any:
			if path == "/routing" || strings.HasSuffix(path, "/models") {
				paths = append(paths, path)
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
			paths = append(paths, path)
		}
	}
	walk(v, "")
	sort.Strings(paths)
	return paths
}

func TestEverySettingHasAnInvalidCase(t *testing.T) {
	var missing []string
	for _, p := range settingPaths() {
		leaf := p[strings.LastIndex(p, "/")+1:]
		found := noInvalidValue[p] != ""
		for _, c := range invalidConfigs {
			found = found || strings.Contains(c.wantField, leaf) || strings.Contains(c.json, `"`+leaf+`"`)
		}
		if !found {
			missing = append(missing, p)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("settings with no invalid case in invalidConfigs (R10): %v; add a bad value, or a reason to noInvalidValue", missing)
	}
}

// The journal's key comes from a file or an environment variable, neither required (owner, 2026-11-26).
func TestJournalKey(t *testing.T) {
	dir := t.TempDir()
	hexKey := strings.Repeat("ab", 32)
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfgFile := func(journal string) string { return write("c.json", `{"journal":`+journal+`}`) }
	none := func(string) string { return "" }

	keyFile := write("key", hexKey+"\n")
	c, err := Load(cfgFile(`{"dir":"`+dir+`","key_file":"`+keyFile+`"}`), none)
	if err != nil || len(c.Journal.Key) != 32 || c.Journal.Off != "" {
		t.Fatalf("key file: %v %d %q", err, len(c.Journal.Key), c.Journal.Off)
	}
	c, err = Load(cfgFile(`{"dir":"`+dir+`"}`), func(n string) string {
		if n == "TRACER_JOURNAL_KEY" {
			return hexKey
		}
		return ""
	})
	if err != nil || len(c.Journal.Key) != 32 {
		t.Fatalf("default environment variable: %v %d", err, len(c.Journal.Key))
	}
	c, err = Load(cfgFile(`{"dir":"`+dir+`"}`), none)
	if err != nil || c.Journal.Key != nil || c.Journal.Off == "" {
		t.Fatalf("no key: the journal must be off with a reason, not an error: %v %q", err, c.Journal.Off)
	}
	if _, err := Load(cfgFile(`{"dir":"`+dir+`","key_file":"`+write("bad", "xyz")+`"}`), none); err == nil {
		t.Fatal("a key that is not 64 hex digits was accepted")
	}
	if _, err := Load(cfgFile(`{"dir":"`+dir+`","key_file":"`+filepath.Join(dir, "missing")+`"}`), none); err == nil {
		t.Fatal("a named key file that does not exist was accepted")
	}
	if _, err := Load(cfgFile(`{"dir":"`+dir+`","key_file":"`+keyFile+`","sync_every":"0s"}`), none); err == nil {
		t.Fatal("sync_every 0 was accepted")
	}
	if _, err := Load(write("q.json", `{"queue":{"max_wait":"10s","per_key":0,"per_model":5}}`), none); err == nil {
		t.Fatal("queue.per_key 0 was accepted")
	}
	if c, err := Load(write("q2.json", `{"queue":{"max_wait":"0s"}}`), none); err != nil || c.Queue.MaxWait != 0 {
		t.Fatalf("queue off: %v", err)
	}
}

// BUG-94: an explicitly named journal.key_file that is empty or whitespace must fail Load instead of silently
// turning the journal off.
func TestBUG94EmptyJournalKeyFileIsAnError(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.key")
	if err := os.WriteFile(empty, []byte("   \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "c.json")
	if err := os.WriteFile(cfgPath, []byte(`{"journal":{"dir":"`+dir+`","key_file":"`+empty+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(cfgPath, noEnv); err == nil {
		t.Fatal("empty journal.key_file was silently ignored")
	}
}

func TestPeripheralConfigValidation(t *testing.T) {
	// Duration MarshalJSON round-trip.
	b, err := json.Marshal(D(1500 * time.Millisecond))
	if err != nil || string(b) != `"1.5s"` {
		t.Fatalf("MarshalJSON: %s %v", b, err)
	}
	var d Duration
	if err := json.Unmarshal(b, &d); err != nil || d.Std() != 1500*time.Millisecond {
		t.Fatalf("UnmarshalJSON: %v %v", d, err)
	}
	if err := json.Unmarshal([]byte(`123`), &d); err == nil {
		t.Fatal("numeric duration accepted")
	}

	dir := t.TempDir()
	hexKey := strings.Repeat("cd", 32)
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// Custom journal.key_env works.
	c, err := Load(write("jenv.json", `{"journal":{"dir":"`+dir+`","key_env":"CUSTOM_JKEY"}}`), func(k string) string {
		if k == "CUSTOM_JKEY" {
			return hexKey
		}
		return ""
	})
	if err != nil || len(c.Journal.Key) != 32 {
		t.Fatalf("custom key_env: %v %d", err, len(c.Journal.Key))
	}

	// Programmatic Validate() edge cases.
	for name, mutate := range map[string]func(*Config){
		"negative max_sched_delay":  func(c *Config) { c.Limits.MaxSchedDelay = D(-time.Millisecond) },
		"first_token > stream":      func(c *Config) { c.Timeouts.FirstToken = c.Timeouts.StreamTotal + D(time.Second) },
		"keep_alive >= cloudflare":  func(c *Config) { c.Timeouts.KeepAliveAfter = D(100 * time.Second) },
		"negative journal keepdays": func(c *Config) { c.Journal.Dir = dir; c.Journal.KeepDays = -1 },
		"zero journal queue":        func(c *Config) { c.Journal.Dir = dir; c.Journal.QueueBytes = 0 },
		"queue max_wait negative":   func(c *Config) { c.Queue.MaxWait = D(-time.Second) },
		"queue max_wait > 10m":      func(c *Config) { c.Queue.MaxWait = D(11 * time.Minute) },
		"queue per_model < per_key": func(c *Config) { c.Queue.PerKey = 10; c.Queue.PerModel = 5 },
		"redis without postgres":    func(c *Config) { c.Store.RedisEnv = "R"; c.Store.RedisURL = "redis://127.0.0.1:6379/0" },
		"empty redis url": func(c *Config) {
			c.Store.PostgresEnv = "P"
			c.Store.PostgresURL = "pg"
			c.Store.Instance = "gw"
			c.Store.RedisEnv = "R"
		},
		"missing store instance": func(c *Config) { c.Store.PostgresEnv = "P"; c.Store.PostgresURL = "pg" },
		"short admin token": func(c *Config) {
			c.Store.PostgresEnv = "P"
			c.Store.PostgresURL = "pg"
			c.Store.Instance = "gw"
			c.Store.AdminEnv = "A"
			c.Store.AdminToken = "short"
		},
		"bad estimate divisors":  func(c *Config) { c.Estimate.ReserveBytesPerToken = 5; c.Estimate.SettleBytesPerToken = 4 },
		"bad request log":        func(c *Config) { c.RequestLog.QueueSize = 0 },
		"small max header bytes": func(c *Config) { c.Limits.MaxHeaderBytes = 1024 },
	} {
		cfg := Default()
		cfg.Derive()
		mutate(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: Validate accepted invalid config", name)
		}
	}
}

// BUG-97 (OP-1): production configs on a public listener must be able to tune upstream_header, first_token,
// and keep_alive_after for long-prompt reasoning models, without exposing internal timeouts (drain) or
// silently breaking failover with keep_alive_after <= upstream_header when only upstream_header is raised.
func TestBUG97ProductionUpstreamTimeoutsConfigurable(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	env := func(k string) string {
		switch k {
		case "K":
			return "upstream-secret"
		case "PG":
			return "postgres://postgres@127.0.0.1:5432/tracer?sslmode=disable"
		}
		return ""
	}
	p := write("ok.json", `{
		"listen":{"public":":8080"},
		"store":{"postgres_env":"PG","instance":"gw1"},
		"timeouts":{"upstream_header":"45s","first_token":"180s","keep_alive_after":"75s"},
		"channels":[{"id":"a","base_url":"https://api.example.com","key_env":"K","profile":"openai","models":{"m":"u"}}],
		"routing":{"m":["a"]}
	}`)
	cfg, err := Load(p, env)
	if err != nil {
		t.Fatalf("public config with timeouts failed: %v", err)
	}
	if cfg.Timeouts.UpstreamHeader.Std() != 45*time.Second || cfg.Timeouts.FirstToken.Std() != 180*time.Second || cfg.Timeouts.KeepAliveAfter.Std() != 75*time.Second {
		t.Fatalf("timeouts not applied: %+v", cfg.Timeouts)
	}

	// Raising only upstream_header to 45s must leave default keep_alive_after above it so failover stays intact.
	pOnlyHeader := write("only-header.json", `{
		"listen":{"public":":8080"},
		"store":{"postgres_env":"PG","instance":"gw1"},
		"timeouts":{"upstream_header":"45s"},
		"channels":[{"id":"a","base_url":"https://api.example.com","key_env":"K","profile":"openai","models":{"m":"u"}}],
		"routing":{"m":["a"]}
	}`)
	cfg2, err := Load(pOnlyHeader, env)
	if err != nil {
		t.Fatalf("only upstream_header failed: %v", err)
	}
	if cfg2.Timeouts.KeepAliveAfter.Std() <= cfg2.Timeouts.UpstreamHeader.Std() {
		t.Fatalf("keep_alive_after (%s) <= upstream_header (%s): keep-alive would lock 200 before header failover",
			cfg2.Timeouts.KeepAliveAfter.Std(), cfg2.Timeouts.UpstreamHeader.Std())
	}

	// Invariant checks on public timeouts.
	for name, body := range map[string]string{
		"zero header":       `{"timeouts":{"upstream_header":"0s"}}`,
		"negative header":   `{"timeouts":{"upstream_header":"-1s"}}`,
		"zero first token":  `{"timeouts":{"first_token":"0s"}}`,
		"zero keep alive":   `{"timeouts":{"keep_alive_after":"0s"}}`,
		"header > first":    `{"timeouts":{"upstream_header":"150s","first_token":"120s"}}`,
		"keepalive >= 100s": `{"timeouts":{"keep_alive_after":"100s"}}`,
	} {
		if _, err := Load(write(name+".json", body), noEnv); err == nil {
			t.Errorf("%s: invalid timeouts accepted", name)
		}
	}

	// test_timeouts on loopback overrides timeouts, while programmatic Timeouts tweaks survive Derive().
	over := LoadOrFatal(t, write("override.json", `{
		"listen":{"public":"127.0.0.1:0"},
		"timeouts":{"upstream_header":"45s","first_token":"180s","keep_alive_after":"75s"},
		"test_timeouts":{"upstream_header":"10s","keep_alive_after":"20s"}
	}`), noEnv)
	if over.Timeouts.UpstreamHeader.Std() != 10*time.Second || over.Timeouts.KeepAliveAfter.Std() != 20*time.Second || over.Timeouts.FirstToken.Std() != 180*time.Second {
		t.Fatalf("test_timeouts overlay: %+v", over.Timeouts)
	}
	prog := Default()
	prog.Timeouts.UpstreamHeader = D(50 * time.Millisecond)
	prog.Timeouts.KeepAliveAfter = D(150 * time.Millisecond)
	prog.Derive()
	if prog.Timeouts.UpstreamHeader.Std() != 50*time.Millisecond || prog.Timeouts.KeepAliveAfter.Std() != 150*time.Millisecond {
		t.Fatalf("Derive clobbered programmatic timeouts: %+v", prog.Timeouts)
	}
}

func LoadOrFatal(t *testing.T, path string, env func(string) string) Config {
	t.Helper()
	cfg, err := Load(path, env)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// The prompt reading rate defaults to 1,000 tokens per second and can be set, or turned off with 0.
func TestPrefillRate(t *testing.T) {
	if d := Default().UpstreamTimeouts.PrefillTokensPerSecond; d != 1000 {
		t.Fatal(d)
	}
	p := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(p, []byte(`{"timeouts":{"prefill_tokens_per_second":0}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p, noEnv)
	if err != nil || cfg.UpstreamTimeouts.PrefillTokensPerSecond != 0 {
		t.Fatalf("%v %d", err, cfg.UpstreamTimeouts.PrefillTokensPerSecond)
	}
}
