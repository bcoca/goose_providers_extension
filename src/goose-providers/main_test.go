// Copyright (C) 2026 Brian Coca
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"reflect"
	"testing"
)

func TestModelsEndpoint(t *testing.T) {
	cases := []struct{ name, base, want string }{
		{"plain host", "https://api.openai.com", "https://api.openai.com/v1/models"},
		{"trailing slash", "https://api.openai.com/", "https://api.openai.com/v1/models"},
		{"already v1", "https://api.example.com/v1", "https://api.example.com/v1/models"},
		{"v1 with trailing slash", "https://api.example.com/v1/", "https://api.example.com/v1/models"},
		{"chat completions stripped", "https://api.example.com/v1/chat/completions", "https://api.example.com/v1/models"},
		{"v1beta root stays", "https://generativelanguage.googleapis.com/v1beta/openai", "https://generativelanguage.googleapis.com/v1beta/openai/models"},
		{"other version root", "https://api.example.com/v2", "https://api.example.com/v2/models"},
		{"version deep in path", "https://api.example.com/gateway/v3/openai", "https://api.example.com/gateway/v3/openai/models"},
		{"version mid path adds nothing", "https://api.example.com/api/v1-foo", "https://api.example.com/api/v1-foo/models"},
		{"unversioned path appends", "https://api.example.com/api", "https://api.example.com/api/v1/models"},
		{"models suffix stripped", "https://api.example.com/v1/models", "https://api.example.com/v1/models"},
	}
	for _, tc := range cases {
		if got := modelsEndpoint(tc.base); got != tc.want {
			t.Errorf("%s: modelsEndpoint(%q) = %q, want %q", tc.name, tc.base, got, tc.want)
		}
	}
}

func TestStripComment(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"no comment", "key: value", "key: value"},
		{"trailing comment", "key: value  # note", "key: value"},
		{"indented full line", "  # note", ""},
		{"full line", "#note", ""},
		{"trailing spaces trimmed", "key: value # note   ", "key: value"},
		{"hash in single quotes", "key: 'http://x/?a=b#frag'", "key: 'http://x/?a=b#frag'"},
		{"hash in double quotes", `key: "a # b"`, `key: "a # b"`},
		{"comment after close quote", "key: 'value'  # note", "key: 'value'"},
		{"no space before hash", "key: a#b", "key: a#b"},
	}
	for _, tc := range cases {
		if got := stripComment(tc.in); got != tc.want {
			t.Errorf("%s: stripComment(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestParseSimpleYAML(t *testing.T) {
	const cfg = `# top comment
GOOSE_PROVIDER: anthropic
active_provider: openai

providers:
  openai:
    model: gpt-x
    enabled: true
  llamacpp:
    model: tiny

search_path:
  - /usr/local/bin

another: value  # trailing comment
`
	root := parseSimpleYAML(cfg)

	if v, ok := root["active_provider"].(string); !ok || v != "openai" {
		t.Errorf("active_provider = %#v, want openai", root["active_provider"])
	}
	if v, ok := root["another"].(string); !ok || v != "value" {
		t.Errorf("another = %#v, want value", root["another"])
	}

	providers, ok := root["providers"].(map[string]any)
	if !ok {
		t.Fatalf("providers section not parsed: %#v", root["providers"])
	}
	openai, ok := providers["openai"].(map[string]any)
	if !ok {
		t.Fatalf("openai provider not parsed: %#v", providers["openai"])
	}
	if v, ok := openai["model"].(string); !ok || v != "gpt-x" {
		t.Errorf("openai.model = %#v, want gpt-x", openai["model"])
	}
	if v, ok := openai["enabled"].(bool); !ok || !v {
		t.Errorf("openai.enabled = %#v, want true", openai["enabled"])
	}
}

func TestResolveActive(t *testing.T) {
	cfg := &configData{
		ActiveProvider: "configprov",
		Providers: map[string]map[string]any{
			"configprov": {"model": "cfg-model"},
			"openai":     {"model": "gpt-x"},
		},
	}
	liveSession := func() *sessionState {
		return &sessionState{ID: "42", Provider: "openai", Model: "gpt-x", Found: true}
	}

	// The live session wins over config.yaml.
	p, m, src, used, warn := resolveActive(cfg, liveSession())
	if p != "openai" || m != "gpt-x" || !used || src != "live session 42" || len(warn) != 0 {
		t.Errorf("live session: got (%q,%q,%q,%v,%v), want (openai,gpt-x,live session 42,true,[])", p, m, src, used, warn)
	}

	// The live session also beats an explicit GOOSE_PROVIDER/GOOSE_MODEL override.
	cfg.EnvProvider, cfg.EnvModel = "override", "ov-model"
	p, m, src, used, warn = resolveActive(cfg, liveSession())
	if p != "openai" || m != "gpt-x" || !used || src != "live session 42" || len(warn) != 0 {
		t.Errorf("live session over env override: got (%q,%q,%q,%v,%v), want (openai,gpt-x,live session 42,true,[])", p, m, src, used, warn)
	}
	// A session without a cached model defers to the env override, then config.
	s := liveSession()
	s.Model = ""
	_, m, _, _, _ = resolveActive(cfg, s)
	if m != "ov-model" {
		t.Errorf("session model fallback = %q, want ov-model (env override)", m)
	}
	cfg.EnvProvider, cfg.EnvModel = "", ""

	// Without a session, GOOSE_PROVIDER beats config.yaml.
	cfg.EnvProvider, cfg.EnvModel = "override", "ov-model"
	p, m, src, used, warn = resolveActive(cfg, &sessionState{})
	if p != "override" || m != "ov-model" || used || src != "GOOSE_PROVIDER environment override" || len(warn) != 0 {
		t.Errorf("env override: got (%q,%q,%q,%v,%v), want (override,ov-model,GOOSE_PROVIDER environment override,false,[])", p, m, src, used, warn)
	}
	cfg.EnvProvider, cfg.EnvModel = "", ""

	// A session without a cached model falls back to the config entry.
	s = liveSession()
	s.Model = ""
	_, m, _, _, _ = resolveActive(cfg, s)
	if m != "gpt-x" {
		t.Errorf("session model fallback = %q, want gpt-x", m)
	}

	// Without a session, config.yaml decides.
	p, m, src, used, warn = resolveActive(cfg, &sessionState{})
	if p != "configprov" || m != "cfg-model" || used || src != "config.yaml active_provider" || len(warn) != 0 {
		t.Errorf("config fallback: got (%q,%q,%q,%v,%v)", p, m, src, used, warn)
	}

	// Nothing at all -> a warning.
	p, _, _, _, warn = resolveActive(&configData{Providers: map[string]map[string]any{}}, &sessionState{})
	if p != "" || len(warn) != 1 {
		t.Errorf("empty config: got (%q,%v), want empty provider and one warning", p, warn)
	}
}

func TestParseModelsPayload(t *testing.T) {
	got, err := parseModelsPayload([]byte(`["m1","m2"]`))
	if err != nil {
		t.Fatalf("bare array: %v", err)
	}
	if want := []modelEntry{{Name: "m1"}, {Name: "m2"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("bare array = %v, want %v", got, want)
	}

	got, err = parseModelsPayload([]byte(`{"data":[{"id":"d","context_limit":8},{"name":"n"},{"model":"z"}]}`))
	if err != nil {
		t.Fatalf("data object: %v", err)
	}
	if want := []modelEntry{{Name: "d", ContextLimit: 8}, {Name: "n"}, {Name: "z"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("data object = %v, want %v", got, want)
	}

	got, err = parseModelsPayload([]byte(`{"models":["q"]}`))
	if err != nil {
		t.Fatalf("models object: %v", err)
	}
	if len(got) != 1 || got[0].Name != "q" {
		t.Errorf("models object = %v, want [q]", got)
	}

	if got, err := parseModelsPayload([]byte(`{"models":"wrong"}`)); err == nil {
		t.Errorf("wrong-typed models = %v, want error", got)
	}
	if got, err := parseModelsPayload([]byte(`}{`)); err == nil {
		t.Errorf("garbage = %v, want error", got)
	}
}
