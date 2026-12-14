// Copyright (C) 2026 Brian Coca
// SPDX-License-Identifier: GPL-3.0-or-later
//
// This program is free software: you can redistribute it and/or modify it
// under the terms of the GNU General Public License as published by the Free
// Software Foundation, either version 3 of the License, or (at your option)
// any later version.
//
// This program is distributed in the hope that it will be useful, but WITHOUT
// ANY WARRANTY; without even the implied warranty of MERCHANTABILITY or FITNESS
// FOR A PARTICULAR PURPOSE. See the GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License along with
// this program. If not, see <https://www.gnu.org/licenses/>.

// Command goose-providers is a single goose stdio extension that exposes the
// models and providers goose actually has available.
//
// Usage:
//
//	goose-providers --mcp                     # MCP stdio server (list_models, list_providers)
//	goose-providers list_models [--provider P] [--live] [--json]
//	goose-providers list_providers [--json]
//
// It deliberately uses only the Go standard library. sessions.db is read with
// the `sqlite3` CLI (override with GOOSE_SQLITE_BIN) because there is no
// WAL-aware SQLite reader in the standard library.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	serverName             = "goose_providers"
	defaultProtocolVersion = "2025-06-18"
	httpTimeout            = 8 * time.Second
	sqliteTimeout          = 8 * time.Second
	maxResponseBytes       = 8 << 20
)

// serverVersion is reported in --help and in the MCP initialize response; it
// can be overridden at build time with -ldflags "-X main.serverVersion=x.y.z".
var serverVersion = "1.0.0"

// --------------------------------------------------------------------- models

// modelEntry is one selectable model.
type modelEntry struct {
	Name         string `json:"name"`
	ContextLimit int64  `json:"context_limit,omitempty"`
	Active       bool   `json:"active,omitempty"`
}

// providerRecord is the provider view used by list_providers.
type providerRecord struct {
	Name         string `json:"name"`
	Active       bool   `json:"active"`
	Enabled      bool   `json:"enabled"`
	Configured   bool   `json:"configured"`
	DisplayName  string `json:"display_name,omitempty"`
	Engine       string `json:"engine,omitempty"`
	BaseURL      string `json:"base_url,omitempty"`
	APIKeyEnv    string `json:"api_key_env,omitempty"`
	APIKeyEnvSet *bool  `json:"api_key_env_set,omitempty"`
	Source       string `json:"source,omitempty"`
}

// modelsResult is the structuredContent of list_models.
type modelsResult struct {
	Provider  string       `json:"provider"`
	Model     string       `json:"model,omitempty"`
	IsActive  bool         `json:"is_active_provider"`
	Source    string       `json:"source"`
	Models    []modelEntry `json:"models"`
	Warnings  []string     `json:"warnings,omitempty"`
	GooseDir  string       `json:"goose_dir,omitempty"`
	SessionDB string       `json:"sessions_db,omitempty"`
}

// providersResult is the structuredContent of list_providers.
type providersResult struct {
	ActiveProvider     string           `json:"active_provider"`
	ActiveSource       string           `json:"active_source"`
	Providers          []providerRecord `json:"providers"`
	Warnings           []string         `json:"warnings,omitempty"`
	GooseDir           string           `json:"goose_dir,omitempty"`
	ConfigPath         string           `json:"config_path,omitempty"`
	CustomProvidersDir string           `json:"custom_providers_dir,omitempty"`
	SessionDB          string           `json:"sessions_db,omitempty"`
}

// --------------------------------------------------------------------- inputs

// configData is the subset of goose's config.yaml that matters here.
type configData struct {
	Path           string
	ActiveProvider string
	EnvProvider    string
	EnvModel       string
	Providers      map[string]map[string]any
	// Root holds every root-level scalar in config.yaml. goose reads provider
	// host variables such as OLLAMA_HOST from here as well as from the
	// environment, so live endpoint discovery needs the same values.
	Root     map[string]any
	Warnings []string
}

// customProvider is one JSON file from goose's custom_providers directory.
type customProvider struct {
	Name           string        `json:"name"`
	Engine         string        `json:"engine"`
	DisplayName    string        `json:"display_name"`
	BaseURL        string        `json:"base_url"`
	APIKeyEnv      string        `json:"api_key_env"`
	Models         []customModel `json:"models"`
	Auth           *authSpec     `json:"auth"`
	TimeoutSeconds float64       `json:"timeout_seconds"`
	Path           string        `json:"-"`
}

type customModel struct {
	Name         string `json:"name"`
	ContextLimit int64  `json:"context_limit"`
}

type authSpec struct {
	Command        string   `json:"command"`
	Args           []string `json:"args"`
	Cwd            string   `json:"cwd"`
	TimeoutSeconds float64  `json:"timeout_seconds"`
}

// sessionState is the live selection for the running session.
type sessionState struct {
	ID       string
	Provider string
	Model    string
	Found    bool
	DBPath   string
	Warnings []string
}

// ------------------------------------------------------------- path handling

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

func gooseConfigDir(override string) string {
	if override != "" {
		return expandHome(override)
	}
	if runtime.GOOS == "windows" {
		appdata := os.Getenv("APPDATA")
		if appdata == "" {
			appdata = filepath.Join(os.Getenv("USERPROFILE"), "AppData", "Roaming")
		}
		return filepath.Join(appdata, "Block", "goose", "config")
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "goose")
}

func gooseDataDir(override string) string {
	if override != "" {
		return expandHome(override)
	}
	if v := os.Getenv("GOOSE_DATA_DIR"); v != "" {
		return expandHome(v)
	}
	switch runtime.GOOS {
	case "windows":
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			base = filepath.Join(os.Getenv("USERPROFILE"), "AppData", "Local")
		}
		return filepath.Join(base, "Block", "goose")
	case "darwin":
		home, _ := os.UserHomeDir()
		return filepath.Join(home, "Library", "Application Support", "Block", "goose")
	default:
		base := os.Getenv("XDG_DATA_HOME")
		if base == "" {
			home, _ := os.UserHomeDir()
			base = filepath.Join(home, ".local", "share")
		}
		return filepath.Join(base, "goose")
	}
}

// ------------------------------------------------------- minimal yaml reader

// parseSimpleYAML understands only the shapes goose's config.yaml uses:
// top-level scalar keys and the "providers" section with scalar-valued
// entries. Block lists such as GOOSE_SEARCH_PATHS are intentionally ignored,
// because nothing here reads them.
func parseSimpleYAML(text string) map[string]any {
	root := map[string]any{}
	providers := map[string]any{}
	section := ""
	provider := ""

	for _, raw := range strings.Split(text, "\n") {
		line := stripComment(raw)
		if strings.TrimSpace(line) == "" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		content := strings.TrimSpace(line)
		key, value, ok := strings.Cut(content, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		value = strings.Trim(value, `'"`)

		if indent == 0 {
			provider = ""
			if key == "providers" {
				section = "providers"
				continue
			}
			section = ""
			if value != "" {
				root[key] = parseScalar(value)
			}
			continue
		}
		if section != "providers" {
			continue
		}
		if value == "" {
			provider = key
			providers[provider] = map[string]any{}
			continue
		}
		if provider != "" {
			providers[provider].(map[string]any)[key] = parseScalar(value)
		}
	}
	root["providers"] = providers
	return root
}

// stripComment removes a trailing YAML comment ("# must be preceded by
// whitespace or start the line") while leaving "#" characters inside quoted
// values intact.
func stripComment(line string) string {
	inSingle, inDouble := false, false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '#':
			if inSingle || inDouble {
				continue
			}
			if i == 0 || line[i-1] == ' ' || line[i-1] == '\t' {
				return strings.TrimRight(line[:i], " \t")
			}
		}
	}
	return line
}

func parseScalar(v string) any {
	switch v {
	case "true", "True":
		return true
	case "false", "False":
		return false
	}
	return v
}

func getString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func getBool(m map[string]any, key string, def bool) bool {
	if m == nil {
		return def
	}
	switch v := m[key].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(v, "true")
	}
	return def
}

// ------------------------------------------------------------ config loading

func loadConfig(dir string) *configData {
	c := &configData{Providers: map[string]map[string]any{}}
	c.Path = filepath.Join(dir, "config.yaml")
	c.EnvProvider = os.Getenv("GOOSE_PROVIDER")
	c.EnvModel = os.Getenv("GOOSE_MODEL")

	data, err := os.ReadFile(c.Path)
	if err != nil {
		c.Warnings = append(c.Warnings, fmt.Sprintf("cannot read %s: %v", c.Path, err))
		return c
	}
	root := parseSimpleYAML(string(data))
	c.Root = root
	if v, ok := root["active_provider"].(string); ok {
		c.ActiveProvider = v
	}
	// Legacy top-level keys, kept as a fallback for older configs.
	if c.ActiveProvider == "" {
		if v, ok := root["GOOSE_PROVIDER"].(string); ok {
			c.ActiveProvider = v
		}
	}
	if c.EnvModel == "" {
		if v, ok := root["GOOSE_MODEL"].(string); ok {
			c.EnvModel = v
		}
	}
	if pm, ok := root["providers"].(map[string]any); ok {
		for name, raw := range pm {
			if m, ok := raw.(map[string]any); ok {
				c.Providers[name] = m
			}
		}
	}
	return c
}

func loadCustomProviders(configDir string) (map[string]*customProvider, string, []string) {
	out := map[string]*customProvider{}
	dir := filepath.Join(configDir, "custom_providers")
	var warnings []string
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			warnings = append(warnings, fmt.Sprintf("cannot read %s: %v", dir, err))
		}
		return out, "", warnings
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("skipping %s: %v", entry.Name(), err))
			continue
		}
		var p customProvider
		if err := json.Unmarshal(data, &p); err != nil {
			warnings = append(warnings, fmt.Sprintf("skipping %s: %v", entry.Name(), err))
			continue
		}
		name := p.Name
		if name == "" {
			name = strings.TrimSuffix(entry.Name(), ".json")
		}
		p.Name = name
		p.Path = path
		out[name] = &p
	}
	return out, dir, warnings
}

func findCustom(custom map[string]*customProvider, name string) *customProvider {
	if p, ok := custom[name]; ok {
		return p
	}
	for key, p := range custom {
		if strings.EqualFold(key, name) {
			return p
		}
	}
	return nil
}

func providerModel(c *configData, provider string) string {
	if m, ok := c.Providers[provider]; ok {
		return getString(m, "model")
	}
	return ""
}

// ---------------------------------------------------------- live session read

func escapeSQL(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

// immutableURI renders path as a file: URI with immutable=1, percent-encoding
// everything the query part would otherwise break on. Immutable handles need
// no locking and never write, but they do not see an uncheckpointed WAL.
func immutableURI(path string) string {
	p := filepath.ToSlash(path)
	if runtime.GOOS == "windows" && !strings.HasPrefix(p, "/") {
		p = "/" + p // C:/... -> /C:/...
	}
	return (&url.URL{Scheme: "file", Path: p, RawQuery: "immutable=1"}).String()
}

func runSQLite(bin, dbPath, query string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), sqliteTimeout)
	defer cancel()

	// Both attempts are read-only; goose's database is never opened for
	// writing. The first works for regular files and for WAL databases whose
	// -shm sidecar is readable. The fallback uses an immutable handle, which
	// needs no locking of any kind, at the cost of not seeing data that is
	// still only in a hot WAL -- the correct trade to keep the tool from
	// touching goose's files.
	attempts := [][]string{
		{"-readonly", "-json", dbPath, query},
		{"-readonly", "-json", immutableURI(dbPath), query},
	}
	for i, args := range attempts {
		cmd := exec.CommandContext(ctx, bin, args...)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err == nil {
			return out, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if i < len(attempts)-1 { // plain read-only failed; retry as immutable read-only
			continue
		}
		return nil, fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil, errors.New("sqlite query failed")
}

func loadSessionState(dbOverride string) sessionState {
	st := sessionState{}
	st.DBPath = dbOverride
	if st.DBPath == "" {
		st.DBPath = filepath.Join(gooseDataDir(""), "sessions", "sessions.db")
	}
	if _, err := os.Stat(st.DBPath); err != nil {
		st.Warnings = append(st.Warnings, fmt.Sprintf("sessions db not found at %s", st.DBPath))
		return st
	}

	bin := os.Getenv("GOOSE_SQLITE_BIN")
	if bin == "" {
		bin = "sqlite3"
	}
	if _, err := exec.LookPath(bin); err != nil {
		st.Warnings = append(st.Warnings, "sqlite3 not found; cannot read the live session, falling back to the environment override or config.yaml")
		return st
	}

	sessionID := os.Getenv("AGENT_SESSION_ID")
	var query string
	if sessionID != "" {
		query = fmt.Sprintf("SELECT id, provider_name, model_config_json FROM sessions WHERE id='%s' LIMIT 1;", escapeSQL(sessionID))
	} else {
		query = "SELECT id, provider_name, model_config_json FROM sessions WHERE session_type='user' ORDER BY updated_at DESC LIMIT 1;"
	}

	out, err := runSQLite(bin, st.DBPath, query)
	if err != nil {
		st.Warnings = append(st.Warnings, fmt.Sprintf("cannot read sessions db: %v", err))
		return st
	}

	var rows []struct {
		ID              string `json:"id"`
		ProviderName    string `json:"provider_name"`
		ModelConfigJSON string `json:"model_config_json"`
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" || trimmed == "[]" {
		if sessionID != "" {
			st.Warnings = append(st.Warnings, fmt.Sprintf("session %s not found in sessions db", sessionID))
		}
		return st
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		st.Warnings = append(st.Warnings, fmt.Sprintf("cannot parse sessions db output: %v", err))
		return st
	}
	if len(rows) == 0 {
		return st
	}
	row := rows[0]
	st.ID = row.ID
	st.Provider = row.ProviderName
	st.Found = row.ID != ""
	if row.ModelConfigJSON != "" {
		var mc struct {
			ModelName string `json:"model_name"`
		}
		if err := json.Unmarshal([]byte(row.ModelConfigJSON), &mc); err == nil {
			st.Model = mc.ModelName
		}
	}
	return st
}

// resolveActive applies the precedence live session -> GOOSE_PROVIDER/GOOSE_MODEL
// environment override -> config.yaml, independently for provider and model.
func resolveActive(c *configData, s *sessionState) (provider, model, source string, usedSession bool, warnings []string) {
	switch {
	case s.Found && s.Provider != "":
		provider = s.Provider
		source = "live session " + s.ID
		usedSession = true
	case c.EnvProvider != "":
		provider = c.EnvProvider
		source = "GOOSE_PROVIDER environment override"
	default:
		provider = c.ActiveProvider
		source = "config.yaml active_provider"
	}

	switch {
	case usedSession && s.Model != "":
		model = s.Model
	case c.EnvModel != "":
		model = c.EnvModel
	default:
		model = providerModel(c, provider)
	}
	if provider == "" {
		warnings = append(warnings, "no active provider found: start a goose session or set active_provider in config.yaml")
	}
	return provider, model, source, usedSession, warnings
}

// ------------------------------------------------------------- list handlers

func listModels(providerArg string, live bool, configDirOverride, dbOverride, dataDirOverride string) modelsResult {
	cfgDir := gooseConfigDir(configDirOverride)
	c := loadConfig(cfgDir)
	custom, _, customWarn := loadCustomProviders(cfgDir)
	dbPath := dbOverride
	if dbPath == "" && dataDirOverride != "" {
		dbPath = filepath.Join(expandHome(dataDirOverride), "sessions", "sessions.db")
	}
	s := loadSessionState(dbPath)

	activeProvider, activeModel, activeSource, _, activeWarn := resolveActive(c, &s)

	warnings := append([]string{}, c.Warnings...)
	warnings = append(warnings, customWarn...)
	warnings = append(warnings, s.Warnings...)
	warnings = append(warnings, activeWarn...)

	provider := providerArg
	if provider == "" {
		provider = activeProvider
	}
	isActive := provider != "" && strings.EqualFold(provider, activeProvider)

	res := modelsResult{
		Provider:  provider,
		IsActive:  isActive,
		Source:    activeSource,
		Models:    []modelEntry{},
		Warnings:  warnings,
		GooseDir:  cfgDir,
		SessionDB: s.DBPath,
	}
	if provider == "" {
		return res
	}

	targetModel := ""
	if isActive {
		targetModel = activeModel
		res.Model = activeModel
	} else {
		targetModel = providerModel(c, provider)
		res.Model = targetModel
	}

	info := findCustom(custom, provider)
	seen := map[string]int{}
	catalogueNote := ""
	if info != nil {
		res.Source = "custom provider " + info.Path
		for _, m := range info.Models {
			if m.Name == "" {
				continue
			}
			seen[m.Name] = len(res.Models)
			res.Models = append(res.Models, modelEntry{Name: m.Name, ContextLimit: m.ContextLimit})
		}
	} else {
		res.Source = "config.yaml only (provider has no custom_providers entry)"
		catalogueNote = fmt.Sprintf("'%s' has no custom_providers entry; its model catalogue lives inside goose", provider)
	}

	liveOK := false
	if live {
		liveInfo := resolveLiveProvider(provider, custom, c, isActive)
		switch {
		case liveInfo.BaseURL == "":
			warnings = append(warnings, fmt.Sprintf("no base_url for provider '%s'; cannot query a models endpoint", provider))
		case strings.EqualFold(liveInfo.Engine, "anthropic"):
			warnings = append(warnings, "live listing for anthropic-compatible providers is not implemented")
		default:
			fetched, err := fetchLiveModels(liveInfo)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("live query via %s failed: %v", modelsEndpoint(liveInfo.BaseURL), err))
			} else {
				liveOK = true
				for _, m := range fetched {
					if _, ok := seen[m.Name]; ok {
						continue
					}
					seen[m.Name] = len(res.Models)
					res.Models = append(res.Models, m)
				}
				res.Source = res.Source + " + live " + modelsEndpoint(liveInfo.BaseURL)
			}
		}
	}
	// A successful live query replaces the "catalogue lives inside goose" note
	// for built-in providers, so do not claim the catalogue is unavailable.
	if catalogueNote != "" && !liveOK {
		warnings = append(warnings, catalogueNote)
	}

	if isActive && targetModel != "" {
		if idx, ok := seen[targetModel]; ok {
			res.Models[idx].Active = true
		} else {
			res.Models = append([]modelEntry{{Name: targetModel, Active: true}}, res.Models...)
		}
	}

	if len(res.Models) == 0 {
		warnings = append(warnings, "no model list available locally; built-in provider catalogues live in goose. Try live=true if the provider exposes an OpenAI-compatible /models endpoint.")
	}
	res.Warnings = warnings
	return res
}

func listProviders(configDirOverride, dbOverride, dataDirOverride string) providersResult {
	cfgDir := gooseConfigDir(configDirOverride)
	c := loadConfig(cfgDir)
	custom, customDir, customWarn := loadCustomProviders(cfgDir)
	dbPath := dbOverride
	if dbPath == "" && dataDirOverride != "" {
		dbPath = filepath.Join(expandHome(dataDirOverride), "sessions", "sessions.db")
	}
	s := loadSessionState(dbPath)

	activeProvider, _, activeSource, _, activeWarn := resolveActive(c, &s)

	warnings := append([]string{}, c.Warnings...)
	warnings = append(warnings, customWarn...)
	warnings = append(warnings, s.Warnings...)
	warnings = append(warnings, activeWarn...)

	names := make([]string, 0, len(c.Providers)+len(custom)+1)
	seen := map[string]bool{}
	add := func(n string) {
		if n == "" || seen[n] {
			return
		}
		seen[n] = true
		names = append(names, n)
	}
	for n := range c.Providers {
		add(n)
	}
	for n := range custom {
		add(n)
	}
	add(activeProvider)

	entries := make([]providerRecord, 0, len(names))
	for _, name := range names {
		cfgEntry, inConfig := c.Providers[name]
		info := findCustom(custom, name)

		rec := providerRecord{
			Name:       name,
			Active:     activeProvider != "" && strings.EqualFold(name, activeProvider),
			Enabled:    false,
			Configured: getBool(cfgEntry, "configured", false),
			Source:     "config.yaml only (no custom_providers entry)",
		}
		if inConfig {
			rec.Enabled = getBool(cfgEntry, "enabled", true)
		}
		if info != nil {
			rec.Engine = info.Engine
			rec.BaseURL = info.BaseURL
			rec.APIKeyEnv = info.APIKeyEnv
			rec.Source = "custom provider " + info.Path
			rec.DisplayName = info.DisplayName
		}
		if rec.DisplayName == "" {
			rec.DisplayName = getString(cfgEntry, "display_name")
		}
		if rec.DisplayName == "" {
			rec.DisplayName = name
		}
		if rec.APIKeyEnv != "" {
			set := os.Getenv(rec.APIKeyEnv) != ""
			rec.APIKeyEnvSet = &set
		}

		if info == nil {
			warnings = append(warnings, fmt.Sprintf("'%s' has no custom_providers entry; its model catalogue lives inside goose", name))
		} else if !inConfig {
			warnings = append(warnings, fmt.Sprintf("custom provider '%s' exists at %s but is not in config.yaml providers", name, info.Path))
		}
		if rec.APIKeyEnvSet != nil && !*rec.APIKeyEnvSet {
			warnings = append(warnings, fmt.Sprintf("'%s' declares api_key_env %s, which is not set in this process's environment (goose may hold the secret in the keyring or secrets.yaml)", name, rec.APIKeyEnv))
		}
		entries = append(entries, rec)
	}

	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].Active != entries[j].Active {
			return entries[i].Active
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})

	if len(entries) == 0 {
		warnings = append(warnings, "no providers configured: run `goose configure` or set active_provider in config.yaml")
	}

	return providersResult{
		ActiveProvider:     activeProvider,
		ActiveSource:       activeSource,
		Providers:          entries,
		Warnings:           warnings,
		GooseDir:           cfgDir,
		ConfigPath:         c.Path,
		CustomProvidersDir: customDir,
		SessionDB:          s.DBPath,
	}
}

// ---------------------------------------------------------------- live models

// builtinProvider is what goose knows about a provider it ships with: the host
// variables goose honours for its endpoint, the endpoint goose falls back to
// when none is set, and the credential variable used for a /models request.
// Only endpoints and defaults documented in goose's provider docs are listed;
// any other provider is still reachable with --live through a custom_providers
// entry, a <NAME>_HOST variable or GOOSE_PROVIDER__HOST.
type builtinProvider struct {
	HostEnv   []string // endpoint variables, most specific first
	Default   string   // endpoint used when no variable is set
	APIKeyEnv string   // credential variable, if one is documented
	Engine    string   // wire flavour; "" and "openai" are OpenAI-compatible
}

var builtinProviders = map[string]builtinProvider{
	// Local servers live on fixed ports unless goose is told otherwise.
	"lmstudio": {HostEnv: []string{"LMSTUDIO_HOST"}, Default: "http://localhost:1234"},
	// OLLAMA_HOST has no documented default, so an unset value is reported
	// rather than guessed.
	"ollama": {HostEnv: []string{"OLLAMA_HOST"}},
	"openai": {
		HostEnv:   []string{"OPENAI_HOST"},
		Default:   "https://api.openai.com",
		APIKeyEnv: "OPENAI_API_KEY",
	},
}

// builtinProviderFor looks a provider up case-insensitively, the same way
// findCustom treats provider names.
func builtinProviderFor(name string) (builtinProvider, bool) {
	b, ok := builtinProviders[strings.ToLower(name)]
	return b, ok
}

// hostValue resolves one host variable the way goose does: the process
// environment wins over config.yaml, which wins over built-in defaults.
func hostValue(c *configData, key string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return getString(c.Root, key)
}

// resolveLiveProvider describes the endpoint a --live query should hit. It
// covers the providers goose ships with, not just custom_providers entries:
//
//  1. an explicit custom_providers/<name>.json entry, which carries the
//     endpoint, wire flavour and credentials for that provider;
//  2. the provider's documented host variable, from the environment first and
//     then from config.yaml;
//  3. GOOSE_PROVIDER__HOST, the generic endpoint override, for the active
//     provider only;
//  4. the provider's documented default endpoint.
//
// The returned provider has an empty BaseURL when nothing supplied one, which
// the caller reports as a warning.
func resolveLiveProvider(name string, custom map[string]*customProvider, c *configData, active bool) *customProvider {
	if info := findCustom(custom, name); info != nil && info.BaseURL != "" {
		return info
	}
	b, known := builtinProviderFor(name)
	p := &customProvider{Name: name, Engine: b.Engine, APIKeyEnv: b.APIKeyEnv}
	for _, key := range b.HostEnv {
		if v := hostValue(c, key); v != "" {
			p.BaseURL = v
			return p
		}
	}
	if active {
		if v := hostValue(c, "GOOSE_PROVIDER__HOST"); v != "" {
			p.BaseURL = v
			return p
		}
	}
	if known {
		p.BaseURL = b.Default
	}
	return p
}

// modelsEndpoint turns a provider base URL into its OpenAI-compatible model
// catalogue URL. A trailing /chat/completions or /models is stripped first, and
// /v1 is only appended when the URL does not already carry a versioned path
// segment such as /v1, /v1beta/openai or /v3.
func modelsEndpoint(baseURL string) string {
	b := strings.TrimRight(baseURL, "/")
	b = strings.TrimSuffix(b, "/chat/completions")
	b = strings.TrimSuffix(b, "/models")
	if !hasVersionSegment(b) {
		b += "/v1"
	}
	return b + "/models"
}

// hasVersionSegment reports whether any path segment of baseURL is a version
// marker: "v" followed by a digit, e.g. "v1", "v1beta" or "v3".
func hasVersionSegment(baseURL string) bool {
	rest := baseURL
	if i := strings.Index(rest, "://"); i >= 0 {
		rest = rest[i+3:]
	}
	i := strings.IndexByte(rest, '/')
	if i < 0 { // scheme://host without a path
		return false
	}
	for _, seg := range strings.Split(rest[i:], "/") {
		if len(seg) >= 2 && seg[0] == 'v' && seg[1] >= '0' && seg[1] <= '9' {
			return true
		}
	}
	return false
}

func providerCredential(p *customProvider) (string, error) {
	if p.APIKeyEnv != "" {
		if v := os.Getenv(p.APIKeyEnv); v != "" {
			return v, nil
		}
	}
	if p.Auth == nil || p.Auth.Command == "" {
		return "", nil
	}
	timeout := p.Auth.TimeoutSeconds
	if timeout <= 0 {
		timeout = 10
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout*float64(time.Second)))
	defer cancel()
	cmd := exec.CommandContext(ctx, p.Auth.Command, p.Auth.Args...)
	if p.Auth.Cwd != "" {
		cmd.Dir = p.Auth.Cwd
	}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("auth command failed: %v", err)
	}
	token := strings.TrimSpace(string(out))
	if token == "" {
		return "", errors.New("auth command returned an empty credential")
	}
	return token, nil
}

func fetchLiveModels(p *customProvider) ([]modelEntry, error) {
	endpoint := modelsEndpoint(p.BaseURL)
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	cred, err := providerCredential(p)
	if err != nil {
		return nil, err
	}
	if cred != "" {
		if strings.EqualFold(p.Engine, "anthropic") {
			req.Header.Set("x-api-key", cred)
			req.Header.Set("anthropic-version", "2023-06-01")
		} else {
			req.Header.Set("Authorization", "Bearer "+cred)
		}
	}

	client := &http.Client{Timeout: httpTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %s", resp.Status)
	}

	return parseModelsPayload(body)
}

// parseModelsPayload accepts the shapes seen in the wild for an
// OpenAI-compatible /models response: a bare array of model ids, or an object
// with a "data" or "models" array. Entries may be bare id strings or objects
// keyed by id/name/model, optionally carrying a context_limit.
func parseModelsPayload(body []byte) ([]modelEntry, error) {
	var entries []json.RawMessage
	var obj struct {
		Data   []json.RawMessage `json:"data"`
		Models []json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(body, &entries); err != nil {
		if err := json.Unmarshal(body, &obj); err != nil {
			return nil, fmt.Errorf("unexpected /models payload: %v", err)
		}
		entries = obj.Data
		if len(entries) == 0 {
			entries = obj.Models
		}
	}

	var out []modelEntry
	for _, raw := range entries {
		var name string
		if err := json.Unmarshal(raw, &name); err == nil {
			if name != "" {
				out = append(out, modelEntry{Name: name})
			}
			continue
		}
		var item struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			Model        string `json:"model"`
			ContextLimit int64  `json:"context_limit"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			continue
		}
		name = item.ID
		if name == "" {
			name = item.Name
		}
		if name == "" {
			name = item.Model
		}
		if name != "" {
			out = append(out, modelEntry{Name: name, ContextLimit: item.ContextLimit})
		}
	}
	return out, nil
}

// ------------------------------------------------------------------- output

func renderModels(r modelsResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "provider: %s\n", r.Provider)
	fmt.Fprintf(&b, "active model: %s\n", r.Model)
	fmt.Fprintf(&b, "source: %s\n", r.Source)
	if r.GooseDir != "" {
		fmt.Fprintf(&b, "goose dir: %s\n", r.GooseDir)
	}
	if r.SessionDB != "" {
		fmt.Fprintf(&b, "sessions db: %s\n", r.SessionDB)
	}
	b.WriteString("\n")
	if len(r.Models) == 0 {
		b.WriteString("(no models listed)\n")
	} else {
		width := 0
		for _, m := range r.Models {
			if len(m.Name) > width {
				width = len(m.Name)
			}
		}
		for _, m := range r.Models {
			marker := " "
			if m.Active {
				marker = "*"
			}
			ctx := ""
			if m.ContextLimit > 0 {
				ctx = fmt.Sprintf("  ctx=%d", m.ContextLimit)
			}
			fmt.Fprintf(&b, "%s %-*s%s\n", marker, width, m.Name, ctx)
		}
	}
	for _, w := range r.Warnings {
		fmt.Fprintf(&b, "! %s\n", w)
	}
	return strings.TrimRight(b.String(), "\n")
}

func renderProviders(r providersResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "active provider: %s", r.ActiveProvider)
	if r.ActiveProvider == "" {
		b.WriteString("(none)")
	}
	if r.ActiveSource != "" {
		fmt.Fprintf(&b, "  (%s)", r.ActiveSource)
	}
	b.WriteString("\n")
	if r.GooseDir != "" {
		fmt.Fprintf(&b, "goose dir: %s\n", r.GooseDir)
	}
	if r.ConfigPath != "" {
		fmt.Fprintf(&b, "config: %s\n", r.ConfigPath)
	}
	if r.CustomProvidersDir != "" {
		fmt.Fprintf(&b, "custom providers: %s\n", r.CustomProvidersDir)
	}
	b.WriteString("\n")
	if len(r.Providers) == 0 {
		b.WriteString("(no providers configured)\n")
	}
	for _, p := range r.Providers {
		marker := " "
		if p.Active {
			marker = "*"
		}
		state := "disabled"
		if p.Enabled {
			state = "enabled"
		}
		fmt.Fprintf(&b, "%s %s  %s", marker, p.Name, state)
		if p.Configured {
			b.WriteString("  configured")
		}
		if p.Engine != "" {
			fmt.Fprintf(&b, "  %s", p.Engine)
		}
		if p.BaseURL != "" {
			fmt.Fprintf(&b, "  %s", p.BaseURL)
		}
		if p.APIKeyEnv != "" && p.APIKeyEnvSet != nil {
			presence := "unset"
			if *p.APIKeyEnvSet {
				presence = "set"
			}
			fmt.Fprintf(&b, "  key:%s(%s)", p.APIKeyEnv, presence)
		}
		b.WriteString("\n")
	}
	for _, w := range r.Warnings {
		fmt.Fprintf(&b, "! %s\n", w)
	}
	return strings.TrimRight(b.String(), "\n")
}

// ---------------------------------------------------------------------- MCP

type toolSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func toolSchemas() []toolSchema {
	return []toolSchema{
		{
			Name:        "list_models",
			Description: "List the models of a goose provider. Defaults to the provider and model currently active",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"provider": map[string]any{
						"type":        "string",
						"description": "Provider id; defaults to the provider currently active",
					},
					"live": map[string]any{
						"type":        "boolean",
						"description": "Also query the provider's OpenAI-compatible /models endpoint",
					},
				},
				"required": []string{},
			},
		},
		{
			Name:        "list_providers",
			Description: "List the LLM providers configured in goose",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
				"required":   []string{},
			},
		},
	}
}

func send(v any) {
	enc := json.NewEncoder(os.Stdout)
	_ = enc.Encode(v)
}

func sendResult(id json.RawMessage, result any) {
	send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func sendError(id json.RawMessage, code int, message string) {
	if id == nil {
		id = json.RawMessage("null")
	}
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": message},
	})
}

func dispatch(method string, params json.RawMessage) (result any, code int, message string) {
	switch {
	case method == "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(params, &p)
		version := p.ProtocolVersion
		if version == "" {
			version = defaultProtocolVersion
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": serverName, "version": serverVersion},
		}, 0, ""
	case method == "ping":
		return map[string]any{}, 0, ""
	case strings.HasPrefix(method, "notifications/"):
		return nil, 0, ""
	case method == "tools/list":
		return map[string]any{"tools": toolSchemas()}, 0, ""
	case method == "tools/call":
		var p struct {
			Name      string `json:"name"`
			Arguments struct {
				Provider string `json:"provider"`
				Live     bool   `json:"live"`
			} `json:"arguments"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, -32602, "invalid params: " + err.Error()
		}
		switch p.Name {
		case "list_models":
			res := listModels(p.Arguments.Provider, p.Arguments.Live, "", "", "")
			return map[string]any{
				"content":           []map[string]any{{"type": "text", "text": renderModels(res)}},
				"structuredContent": res,
				"isError":           false,
			}, 0, ""
		case "list_providers":
			res := listProviders("", "", "")
			return map[string]any{
				"content":           []map[string]any{{"type": "text", "text": renderProviders(res)}},
				"structuredContent": res,
				"isError":           false,
			}, 0, ""
		default:
			return nil, -32602, "unknown tool: " + p.Name
		}
	default:
		return nil, -32601, "unknown method: " + method
	}
}

func serve() {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			sendError(nil, -32700, "parse error: "+err.Error())
			continue
		}
		id, hasID := req["id"]
		var method string
		if raw, ok := req["method"]; ok {
			_ = json.Unmarshal(raw, &method)
		}
		result, code, message := dispatch(method, req["params"])
		if code != 0 {
			if hasID {
				sendError(id, code, message)
			}
			continue
		}
		if result == nil || !hasID {
			continue
		}
		sendResult(id, result)
	}
	if err := scanner.Err(); err != nil {
		// A clean stdin close reports nil; a real read error (for example a
		// line longer than the buffer) would otherwise vanish silently.
		fmt.Fprintf(os.Stderr, "%s: input: %v\n", serverName, err)
		os.Exit(1)
	}
}

// ---------------------------------------------------------------------- CLI

func usage() {
	fmt.Fprintf(os.Stderr, `goose-providers %s

Usage:
  goose-providers --mcp
  goose-providers list_models [--provider P] [--live] [--json]
  goose-providers list_providers [--json]

Environment:
  AGENT_SESSION_ID     set by goose; selects the live session row
  GOOSE_PROVIDER       overrides the active provider
  GOOSE_MODEL          overrides the active model
  GOOSE_SQLITE_BIN     sqlite3 executable (default: sqlite3)
  XDG_CONFIG_HOME      goose config dir base
  XDG_DATA_HOME        goose data dir base
  GOOSE_DATA_DIR       goose data dir override
`, serverVersion)
}

func main() {
	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "--mcp", "mcp", "serve":
			serve()
			return
		case "-h", "--help", "help":
			usage()
			return
		}
	}
	if len(args) == 0 {
		usage()
		os.Exit(2)
	}

	switch args[0] {
	case "list_models", "models":
		os.Exit(cmdListModels(args[1:]))
	case "list_providers", "providers":
		os.Exit(cmdListProviders(args[1:]))
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", args[0])
		usage()
		os.Exit(2)
	}
}

func cmdListModels(args []string) int {
	fs := flag.NewFlagSet("list_models", flag.ContinueOnError)
	provider := fs.String("provider", "", "provider id (defaults to currently active)")
	live := fs.Bool("live", false, "also query the provider's OpenAI-compatible /models endpoint")
	asJSON := fs.Bool("json", false, "machine-readable output")
	gooseDir := fs.String("goose-dir", "", "override goose's config directory")
	sessionsDB := fs.String("sessions-db", "", "override the sessions.db path")
	dataDir := fs.String("data-dir", "", "override goose's data directory")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	res := listModels(*provider, *live, *gooseDir, *sessionsDB, *dataDir)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
	} else {
		fmt.Println(renderModels(res))
	}
	if len(res.Models) == 0 {
		return 1
	}
	return 0
}

func cmdListProviders(args []string) int {
	fs := flag.NewFlagSet("list_providers", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "machine-readable output")
	gooseDir := fs.String("goose-dir", "", "override goose's config directory")
	sessionsDB := fs.String("sessions-db", "", "override the sessions.db path")
	dataDir := fs.String("data-dir", "", "override goose's data directory")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	res := listProviders(*gooseDir, *sessionsDB, *dataDir)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
	} else {
		fmt.Println(renderProviders(res))
	}
	if len(res.Providers) == 0 {
		return 1
	}
	return 0
}
