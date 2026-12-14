# goose-providers

A small, dependency-free [goose](https://goose-docs.ai/) extension that reports
the LLM providers and models your goose installation actually has configured.

It answers the question "what can I select right now?" by reading goose's own
configuration (`config.yaml`, `custom_providers/*.json`) and, when available,
the live session row in `sessions.db`. It is deliberately implemented with only
the Go standard library; the `sqlite3` CLI is used to read the sessions
database.

## Features

- **`list_providers`** — every provider known to goose, which one is active,
  whether it is enabled/configured, and its engine, base URL, and API-key
  environment variable.
- **`list_models`** — the models available for a provider, with the active model
  marked. Defaults to the provider currently active in your session.
- **Live model discovery** — optionally query an OpenAI-compatible `/models`
  endpoint (or use the provider's configured auth command) with `live`, for
  custom providers and for the providers goose ships with.
- **Two interfaces** — an MCP stdio server for goose, and a plain CLI for
  scripts.

## Requirements

- Go 1.26 or newer to build.
- `sqlite3` on `PATH` (or set `GOOSE_SQLITE_BIN`) for live-session detection.
  Without it, the extension falls back to `config.yaml` and emits a warning.

## Build and install

```sh
make build     # build/goose-providers
make install   # copy it into goose's extension directory
```

`make install` copies the binary to
`~/.config/goose/extensions/goose-providers`. Installation does not touch
goose's configuration; register the extension by adding this entry to
`~/.config/goose/config.yaml`:

```yaml
extensions:
  goose-providers:
    name: goose-providers
    type: stdio
    enabled: true
    cmd: '/home/you/.config/goose/extensions/goose-providers'
    args: ["--mcp"]
    timeout: 300
```

Start or restart a goose session afterwards and the `list_providers` and
`list_models` tools are available. `make uninstall` removes the installed
binary; the registration entry above needs removing by hand. Both targets
accept `GOOSE_CONFIG_DIR`, `GOOSE_EXT_DIR`, and `GOOSE_EXT_BIN` overrides, and
`make help` lists every target.

The version reported to goose comes from the build: the default is `1.0.0` and
it can be set with `make build VERSION=1.2.3`. Testing runs through
`make check` (format, vet, and unit tests), which is also what the CI workflow
runs on every push and pull request.

## CLI usage

```sh
# Providers configured in goose, with the active one marked
goose-providers list_providers

# Models for the active provider
goose-providers list_models

# Models for a specific provider
goose-providers list_models --provider openai

# Also query the provider's OpenAI-compatible /models endpoint
goose-providers list_models --provider openai --live

# Machine-readable output
goose-providers list_providers --json
goose-providers list_models --json
```

`list_models` exits `1` when no models were found; `list_providers` exits `1`
when no providers are configured. Invalid usage exits `2`.

Both subcommands accept `--goose-dir`, `--data-dir`, and `--sessions-db` to
override the discovered paths, which is handy for inspecting another goose
installation or a copy of `sessions.db`.

## How the active selection is resolved

For the active provider and model, precedence is:

1. The live session row in `sessions.db` (matched via `AGENT_SESSION_ID`, or the
   most recently updated user session when running outside goose).
2. `GOOSE_PROVIDER` / `GOOSE_MODEL` environment variables (explicit override).
3. `active_provider` in `config.yaml` and the provider's `model` entry.

Precedence is applied independently per field: a session row with a provider
but no cached model defers the model to `GOOSE_MODEL`, then to the config entry.

Model catalogues themselves come from the provider's JSON file in
`~/.config/goose/custom_providers/`. Providers goose ships with have no such
file: their catalogue lives inside goose, and the extension says so in a warning
unless a live query succeeds.

## Live model discovery

`--live` asks the provider's OpenAI-compatible `/models` endpoint for its
catalogue and merges the answer into whatever was listed locally. It works for
custom providers and for the providers goose ships with. The endpoint is
resolved in this order, which follows the precedence goose itself applies
(environment, then `config.yaml`, then defaults):

1. the `custom_providers/<name>.json` entry, which carries `base_url`, `engine`,
   and the credential settings for that provider;
2. the provider's host variable, read from the environment first and then from
   the same key at the root of `config.yaml` (goose reads provider host
   variables from both);
3. `GOOSE_PROVIDER__HOST`, goose's generic endpoint override, when the requested
   provider is also the active one;
4. the provider's default endpoint, where one is known.

| Provider | Host variable | Default endpoint |
| --- | --- | --- |
| `lmstudio` | `LMSTUDIO_HOST` | `http://localhost:1234` |
| `ollama` | `OLLAMA_HOST` | none documented, so an unset variable is reported instead of guessed |
| `openai` | `OPENAI_HOST` | `https://api.openai.com` (authenticated with `OPENAI_API_KEY`) |

Any other provider works with `--live` once a `base_url` or
`GOOSE_PROVIDER__HOST` supplies an endpoint; without one the extension warns
that it has nowhere to query. Anthropic-compatible endpoints are reported as not
implemented.

## Configuration discovery

The extension looks in the standard goose locations:

| Platform | Config directory | Data directory |
| --- | --- | --- |
| Linux/other | `$XDG_CONFIG_HOME/goose` (default `~/.config/goose`) | `$XDG_DATA_HOME/goose` (default `~/.local/share/goose`) |
| macOS | `~/.config/goose` | `~/Library/Application Support/Block/goose` |
| Windows | `%APPDATA%\Block\goose\config` | `%LOCALAPPDATA%\Block\goose` |

The sessions database is expected at `<data dir>/sessions/sessions.db`.

## Environment variables

| Variable | Purpose |
| --- | --- |
| `AGENT_SESSION_ID` | Session id set by goose; selects the live session row. |
| `GOOSE_PROVIDER` | Overrides the active provider. |
| `GOOSE_MODEL` | Overrides the active model. |
| `GOOSE_PROVIDER__HOST` | Endpoint used for a live query of the active provider. |
| `LMSTUDIO_HOST`, `OLLAMA_HOST`, `OPENAI_HOST` | Provider endpoints for live queries; read from the environment, then from `config.yaml`. |
| `GOOSE_SQLITE_BIN` | `sqlite3` executable to use (default: `sqlite3`). |
| `GOOSE_DATA_DIR` | Overrides goose's data directory. |
| `XDG_CONFIG_HOME` | Base for the goose config directory. |
| `XDG_DATA_HOME` | Base for the goose data directory. |

The database is opened read-only; the extension never writes to goose's files.

## License

Copyright (C) 2026 Brian Coca

This program is free software: you can redistribute it and/or modify it under
the terms of the GNU General Public License as published by the Free Software
Foundation, either version 3 of the License, or (at your option) any later
version.

This program is distributed in the hope that it will be useful, but WITHOUT ANY
WARRANTY; without even the implied warranty of MERCHANTABILITY or FITNESS FOR A
PARTICULAR PURPOSE. See the GNU General Public License for more details.

You should have received a copy of the GNU General Public License along with
this program. If not, see <https://www.gnu.org/licenses/>. The full text is in
[LICENSE](LICENSE).
