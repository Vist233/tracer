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
		if k == "LLMGW_UPSTREAM_KEY" {
			return "test-key"
		}
		return ""
	}
	cfg, err := Load(filepath.Join("..", "..", "configs", "gateway.example.json"), env)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Upstream.APIKey != "test-key" {
		t.Fatal("secret not read from the environment")
	}
}

func TestSecretNeverSerialized(t *testing.T) {
	cfg := Default()
	cfg.Upstream.APIKey = "very-secret"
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
		{"bad duration", `{"timeouts":{"drain":"soon"}}`, `invalid duration "soon"`},
		{"admin exposed", `{"listen":{"admin":"0.0.0.0:8081"}}`, "listen.admin"},
		{"ops exposed", `{"listen":{"ops":":9090"}}`, "listen.ops"},
		{"no port", `{"listen":{"public":"localhost"}}`, "listen.public"},
		{"idle gap over cloudflare", `{"timeouts":{"idle_gap":"100s"}}`, "timeouts.idle_gap"},
		{"zero timeout", `{"timeouts":{"client_write":"0s"}}`, "timeouts.client_write"},
		{"budget below one body", `{"limits":{"max_body_bytes":1000,"body_budget_bytes":999}}`, "limits.body_budget_bytes"},
		{"bad cidr", `{"trusted_proxies":["1.2.3.4"]}`, "trusted_proxies[0]"},
		{"bad upstream", `{"upstream":{"base_url":"ftp://x"}}`, "upstream.base_url"},
		{"missing secret", `{"upstream":{"api_key_env":"NOPE"}}`, "upstream.api_key_env"},
		{"trailing data", `{} {}`, "unexpected data"},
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
