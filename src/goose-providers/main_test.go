// Copyright (C) 2026 Brian Coca
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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

// ------------------------------------------------------------- live listing

// providerEnvKeys are every variable resolveLiveProvider consults; tests blank
// them so the developer's own goose setup cannot change the outcome.
var providerEnvKeys = []string{
	"LMSTUDIO_HOST", "OLLAMA_HOST", "OPENAI_HOST", "GOOSE_PROVIDER__HOST",
}

// newModelsServer serves an OpenAI-compatible /models payload for ids and fails
// the test if any other path is requested.
func newModelsServer(t *testing.T, ids ...string) *httptest.Server {
	t.Helper()
	data := make([]map[string]string, 0, len(ids))
	for _, id := range ids {
		data = append(data, map[string]string{"id": id})
	}
	body, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		t.Fatal(err)
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("requested %s, want /v1/models", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
}

// writeCustomProvider writes one custom_providers/<name>.json entry into dir.
func writeCustomProvider(t *testing.T, dir, name, body string) {
	t.Helper()
	cpDir := filepath.Join(dir, "custom_providers")
	if err := os.MkdirAll(cpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cpDir, name+".json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func modelNames(models []modelEntry) []string {
	names := make([]string, 0, len(models))
	for _, m := range models {
		names = append(names, m.Name)
	}
	return names
}

// clearProviderEnv keeps a test independent of the machine it runs on.
func clearProviderEnv(t *testing.T) {
	t.Helper()
	for _, key := range append(providerEnvKeys, "GOOSE_PROVIDER", "GOOSE_MODEL") {
		t.Setenv(key, "")
	}
}

func TestResolveLiveProvider(t *testing.T) {
	custom := map[string]*customProvider{
		"enmaas": {Name: "enmaas", Engine: "openai", BaseURL: "https://custom.example/v1", APIKeyEnv: "ENMAAS_KEY"},
	}
	cases := []struct {
		name     string
		env      map[string]string
		root     map[string]any
		custom   map[string]*customProvider
		provider string
		active   bool
		wantURL  string
		wantKey  string
	}{
		{
			name:     "custom provider entry wins",
			provider: "enmaas",
			wantURL:  "https://custom.example/v1",
			wantKey:  "ENMAAS_KEY",
		},
		{
			name:     "custom entry beats the builtin host variable",
			env:      map[string]string{"LMSTUDIO_HOST": "http://env:1234"},
			custom:   map[string]*customProvider{"lmstudio": {Name: "lmstudio", BaseURL: "http://mine:9999"}},
			provider: "lmstudio",
			wantURL:  "http://mine:9999",
		},
		{
			name:     "custom entry without a base_url falls back to the builtin default",
			custom:   map[string]*customProvider{"lmstudio": {Name: "lmstudio"}},
			provider: "lmstudio",
			wantURL:  "http://localhost:1234",
		},
		{
			name:     "environment beats config.yaml",
			env:      map[string]string{"LMSTUDIO_HOST": "http://env:1234"},
			root:     map[string]any{"LMSTUDIO_HOST": "http://config:1234"},
			provider: "lmstudio",
			wantURL:  "http://env:1234",
		},
		{
			name:     "config.yaml beats the documented default",
			root:     map[string]any{"LMSTUDIO_HOST": "http://config:1234"},
			provider: "lmstudio",
			wantURL:  "http://config:1234",
		},
		{
			name:     "documented default is the last resort",
			provider: "lmstudio",
			wantURL:  "http://localhost:1234",
		},
		{
			name:     "builtin lookup ignores provider name case",
			provider: "LMStudio",
			wantURL:  "http://localhost:1234",
		},
		{
			name:     "openai default keeps its credential variable",
			provider: "openai",
			wantURL:  "https://api.openai.com",
			wantKey:  "OPENAI_API_KEY",
		},
		{
			name:     "ollama variable is honoured",
			env:      map[string]string{"OLLAMA_HOST": "http://ollama:11434"},
			provider: "ollama",
			wantURL:  "http://ollama:11434",
		},
		{
			name:     "ollama has no documented default to guess",
			provider: "ollama",
			wantURL:  "",
		},
		{
			name:     "generic host override applies to the active provider",
			root:     map[string]any{"GOOSE_PROVIDER__HOST": "https://gateway.example"},
			provider: "unknown-provider",
			active:   true,
			wantURL:  "https://gateway.example",
		},
		{
			name:     "generic host override does not leak to other providers",
			root:     map[string]any{"GOOSE_PROVIDER__HOST": "https://gateway.example"},
			provider: "unknown-provider",
			wantURL:  "",
		},
		{
			name:     "unknown provider without any variable has no endpoint",
			provider: "openrouter",
			wantURL:  "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearProviderEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			providers := custom
			if tc.custom != nil {
				providers = tc.custom
			}
			got := resolveLiveProvider(tc.provider, providers, &configData{Root: tc.root}, tc.active)
			if got.BaseURL != tc.wantURL {
				t.Errorf("BaseURL = %q, want %q", got.BaseURL, tc.wantURL)
			}
			if got.APIKeyEnv != tc.wantKey {
				t.Errorf("APIKeyEnv = %q, want %q", got.APIKeyEnv, tc.wantKey)
			}
		})
	}
}

// TestListModelsLiveCustomProvider is the regression guard for the shadowed
// provider lookup that silently disabled --live for custom providers.
func TestListModelsLiveCustomProvider(t *testing.T) {
	clearProviderEnv(t)
	srv := newModelsServer(t, "live-model")
	defer srv.Close()
	dir := t.TempDir()
	writeCustomProvider(t, dir, "myprov", `{"name":"myprov","base_url":"`+srv.URL+`","models":[{"name":"static-model"}]}`)

	res := listModels("myprov", true, dir, filepath.Join(dir, "none.db"), "")
	if got, want := modelNames(res.Models), []string{"static-model", "live-model"}; !reflect.DeepEqual(got, want) {
		t.Errorf("models = %v, want %v", got, want)
	}
	if want := "+ live " + srv.URL + "/v1/models"; !strings.Contains(res.Source, want) {
		t.Errorf("source = %q, want it to contain %q", res.Source, want)
	}
}

// TestListModelsLiveBuiltinProvider covers a provider goose ships with but the
// user never put in custom_providers: the endpoint comes from the host
// variable, and the live list replaces the "no custom_providers entry" note.
func TestListModelsLiveBuiltinProvider(t *testing.T) {
	clearProviderEnv(t)
	srv := newModelsServer(t, "google/gemma-4-e4b", "ibm/granite-4-h-tiny")
	defer srv.Close()
	t.Setenv("LMSTUDIO_HOST", srv.URL)

	res := listModels("lmstudio", true, t.TempDir(), filepath.Join(t.TempDir(), "none.db"), "")
	if got, want := modelNames(res.Models), []string{"google/gemma-4-e4b", "ibm/granite-4-h-tiny"}; !reflect.DeepEqual(got, want) {
		t.Errorf("models = %v, want %v", got, want)
	}
	if want := "+ live " + srv.URL + "/v1/models"; !strings.Contains(res.Source, want) {
		t.Errorf("source = %q, want it to contain %q", res.Source, want)
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, "no custom_providers entry") || strings.Contains(w, "no base_url") {
			t.Errorf("unexpected warning after a successful live query: %q", w)
		}
	}
}

// TestListModelsLiveBuiltinFailureIsReported keeps an unreachable builtin
// endpoint a warning instead of silence: the message must name the URL that was
// tried, so a wrong LMSTUDIO_HOST is diagnosable.
func TestListModelsLiveBuiltinFailureIsReported(t *testing.T) {
	clearProviderEnv(t)
	// 127.0.0.1:1 refuses connections quickly and is never a real provider.
	t.Setenv("LMSTUDIO_HOST", "http://127.0.0.1:1")

	res := listModels("lmstudio", true, t.TempDir(), filepath.Join(t.TempDir(), "none.db"), "")
	warned := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "live query via http://127.0.0.1:1/v1/models failed:") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("warnings = %v, want a live-query failure for the configured endpoint", res.Warnings)
	}
}
