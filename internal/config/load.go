package config

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

// Load reads the JSON file at path over the defaults (path "" means defaults only), fills
// secrets from the environment through getenv, derives dependent values and validates.
// Unknown fields are errors, so a typo cannot silently fall back to a default.
func Load(path string, getenv func(string) string) (Config, error) {
	cfg := Default()
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return Config{}, fmt.Errorf("config: %w", err)
		}
		if err := Decode(b, &cfg); err != nil {
			return Config{}, fmt.Errorf("config %s: %w", path, err)
		}
	}
	for i := range cfg.Channels {
		if ch := &cfg.Channels[i]; ch.APIKeyEnv != "" {
			ch.APIKey = getenv(ch.APIKeyEnv)
		}
	}
	if cfg.Store.PostgresEnv != "" {
		cfg.Store.PostgresURL = getenv(cfg.Store.PostgresEnv)
	}
	if cfg.Store.AdminEnv != "" {
		cfg.Store.AdminToken = getenv(cfg.Store.AdminEnv)
	}
	if cfg.Store.RedisEnv != "" {
		cfg.Store.RedisURL = getenv(cfg.Store.RedisEnv)
	}
	if err := cfg.Journal.loadKey(getenv); err != nil {
		return Config{}, err
	}
	cfg.Derive()
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Decode overlays JSON onto cfg, rejecting unknown fields and trailing data.
func Decode(b []byte, cfg *Config) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return err
	}
	// More is false before a stray } or ]: it answers "another item in this array or object?", not
	// "anything left?" (BUG-80). Only the end of the input may follow.
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("unexpected data after the config object")
	}
	return nil
}

// Derive fills values computed from others when they are zero (idempotent).
func (c *Config) Derive() {
	def := Default().UpstreamTimeouts
	if c.UpstreamTimeouts.UpstreamHeader != def.UpstreamHeader {
		c.Timeouts.UpstreamHeader = c.UpstreamTimeouts.UpstreamHeader
	}
	if c.UpstreamTimeouts.FirstToken != def.FirstToken {
		c.Timeouts.FirstToken = c.UpstreamTimeouts.FirstToken
	}
	if c.UpstreamTimeouts.KeepAliveAfter != def.KeepAliveAfter {
		c.Timeouts.KeepAliveAfter = c.UpstreamTimeouts.KeepAliveAfter
	}
	if c.Test != nil {
		overlay(&c.Timeouts, *c.Test)
	}
	for i := range c.Channels {
		if c.Channels[i].Access == "" {
			c.Channels[i].Access = AccessAll
		}
	}
	if c.Limits.MaxBodyBytes == 0 {
		c.Limits.MaxBodyBytes = c.Limits.MaxContextTokens * BytesPerTokenBound
	}
	if c.Limits.MaxResponseBytes == 0 {
		c.Limits.MaxResponseBytes = c.Limits.MaxContextTokens * BytesPerTokenBound
	}
}

// overlay copies the non-zero durations of src into dst.
func overlay(dst *Timeouts, src Timeouts) {
	for _, p := range []struct {
		d *Duration
		s Duration
	}{
		{&dst.ClientHeader, src.ClientHeader}, {&dst.ClientBody, src.ClientBody}, {&dst.UpstreamConnect, src.UpstreamConnect},
		{&dst.UpstreamHeader, src.UpstreamHeader}, {&dst.FirstToken, src.FirstToken}, {&dst.IdleGap, src.IdleGap},
		{&dst.ClientWrite, src.ClientWrite}, {&dst.StreamTotal, src.StreamTotal}, {&dst.NonStreamTotal, src.NonStreamTotal},
		{&dst.ClientIdle, src.ClientIdle}, {&dst.Drain, src.Drain}, {&dst.KeepAliveAfter, src.KeepAliveAfter}, {&dst.KeepAliveEvery, src.KeepAliveEvery},
		{&dst.KeyReload, src.KeyReload},
	} {
		if p.s != 0 {
			*p.d = p.s
		}
	}
}

// loadKey finds the journal's key: the file when one is named (it must then be readable and valid), else the
// environment variable. No key at all turns the journal off with a reason; a wrong one is an error.
func (j *Journal) loadKey(getenv func(string) string) error {
	if j.Dir == "" {
		return nil
	}
	var text, from string
	switch {
	case j.KeyFile != "":
		b, err := os.ReadFile(j.KeyFile)
		if err != nil {
			return fmt.Errorf("config: journal.key_file: %w", err)
		}
		text, from = string(b), "journal.key_file"
	case j.KeyEnv != "":
		text, from = getenv(j.KeyEnv), j.KeyEnv
	}
	text = strings.TrimSpace(text)
	if text == "" {
		if j.KeyFile != "" {
			return fmt.Errorf("config: %s: the journal key must be 64 hex digits", from)
		}
		j.Off = "no key (journal.key_file, or the environment variable " + j.KeyEnv + ")"
		return nil
	}
	key, err := hex.DecodeString(text)
	if err != nil || len(key) != 32 {
		return fmt.Errorf("config: %s: the journal key must be 64 hex digits", from)
	}
	j.Key = key
	return nil
}
