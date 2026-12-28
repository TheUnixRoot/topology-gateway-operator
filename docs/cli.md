# The `topology` command

`topology` signs developers in at the identity provider of a gateway and gives their coding agents valid tokens. Nobody handles an API key. It is one static binary for Linux, macOS and Windows:

```sh
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=v0.2.0" -o topology ./cmd/topology
```

Put it on the `PATH`. Otherwise `configure` writes its full path into the settings of the agents.

## Sign in

```sh
topology login --gateway https://gateway.example.com
topology whoami
```

`login` reads the issuer and the audience from `GET /.well-known/topology-auth` of the gateway, shows them, and opens the browser (authorization code flow with PKCE, callback on `127.0.0.1`). Look at the line `Sign-in:` before you type a password: the gateway named that host. On a server or over SSH, use the device flow:

```sh
topology login --gateway https://gateway.example.com --device-flow
```

| Flag | Use |
|---|---|
| `--issuer`, `--audience`, `--client-id` | Replace what the gateway says. The client is `topology-cli` by default. |
| `--scopes` | Default: `openid profile email offline_access`, and `groups` where the provider lists it. |
| `--audience-param` | How to ask for the audience: `audience` (default, Auth0 and Hydra need it), `resource` (RFC 8707), `both` or `none`. |
| `--callback-port` | For providers that do not accept any port on `127.0.0.1`. |
| `--no-browser`, `--timeout` | Only print the URL; how long to wait for it (3 minutes). |
| `--insecure-http` | Accept `http` for other hosts than this computer. For tests only. |

### What the identity provider needs

- A public client (no secret), by default `topology-cli`, with PKCE S256 and the redirect URI `http://127.0.0.1/callback` with any port. For the device flow, that grant.
- The audience of the gateway (`gatewayAuth.oidc.audience`) in the access token or, if the audience is the client itself, in the ID token. `login` checks both, takes the one that fits, and names the audiences it got when none does. In Keycloak this is an audience mapper; Entra ID needs a scope of the API, such as `--scopes "openid offline_access api://<id>/.default" --audience-param none`.
- The claim with the groups, for `TeamPolicy`.
- Refresh tokens, or people sign in again every time a token ends.

### URLs

The hosts of the gateway, the issuer and the endpoints of the provider may only have letters, digits, `.`, `-` and `_` (and a port, or an IPv6 address without a zone). Write an internationalised name in its `xn--` form. In the path of the gateway, `$`, `&`, `,` and `;` are percent-encoded, because the URL is part of commands for a shell.

## Tokens

`topology token` prints a token that is valid for 60 seconds or more, and nothing else. It refreshes when needed; calls in parallel share one refresh, so rotating refresh tokens are safe. If the provider is away, it prints the old token while that is valid. If the provider only issues tokens shorter than 60 seconds, every call refreshes.

| Exit code | Meaning |
|---|---|
| 0 | done |
| 1 | an error, such as a provider that does not answer |
| 2 | wrong usage |
| 3 | only a new `topology login` helps |

The gateway is the one of `--gateway`, of `TOPOLOGY_GATEWAY`, or of the last login. Sessions of several gateways can exist at the same time; `topology logout` forgets one, and fails with exit code 1 when `--gateway` or `TOPOLOGY_GATEWAY` names one that has no session. They are in `sessions.json` below `topology` in the configuration directory of the user (`~/.config`, `~/Library/Application Support`, `%AppData%`), or in `TOPOLOGY_CONFIG_DIR`. The file has mode 0600 and holds the refresh token in clear text, like the files of most command-line tools: protect the home directory.

`topology whoami` decodes the token on this computer. It does not verify the signature; only the gateway does.

## Coding agents

```sh
topology configure claude-code            # prints the settings and the path of the file
topology configure claude-code --write    # merges them into the file
```

`--write` only touches the keys it needs. Comments, order and other settings stay, and the old file is kept as `<file>.<time>.bak`. It changes nothing when the file is already right, is a symbolic link, cannot be parsed, has a key twice that matters here, or holds a key of another service that the agent would send to the gateway. Headers and query parameters of your own (`ANTHROPIC_CUSTOM_HEADERS`, `http_headers`, `env_http_headers` and `query_params` of Codex, `options.headers` of OpenCode) count as such when the base URL next to them is not that of the gateway. No token is ever written to the file of an agent.

| Agent | File | Endpoint | Token | Checked with |
|---|---|---|---|---|
| Claude Code | `~/.claude/settings.json` | `/v1/messages` | runs `topology token` | 2.1.358 |
| Codex | `~/.codex/config.toml` | `/v1/responses` | runs `topology token` | 0.180.0 |
| OpenCode | `~/.config/opencode/opencode.json` (or `.jsonc`) | `/v1/chat/completions` | variable, at the start | 1.19.6 |
| Copilot CLI | `copilot.sh` or `copilot.ps1` next to the sessions | `/v1/chat/completions` | runs `topology token` | 1.0.129 |
| Cline CLI | `~/.cline/data/settings/providers.json` | `/v1/chat/completions` | variable, at the start | 3.0.77 |

Checked on 2026-12-27 on Linux: each agent, with the settings that `--write` makes, sent a request with the token to a test server. The variables that move these files (`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `XDG_CONFIG_HOME`, `CLINE_DIR`, `CLINE_DATA_DIR`, `CLINE_PROVIDER_SETTINGS_PATH`) are respected.

`--model` sets the model. The default for OpenCode, Copilot and Cline is `topology-auto`; Claude Code and Codex keep the one they have.

### Claude Code

```json
{
  "apiKeyHelper": "topology token --gateway https://gateway.example.com",
  "env": {
    "ANTHROPIC_BASE_URL": "https://gateway.example.com",
    "CLAUDE_CODE_API_KEY_HELPER_TTL_MS": "50000"
  }
}
```

`ANTHROPIC_AUTH_TOKEN` and `ANTHROPIC_API_KEY` win over the helper: unset them. `ANTHROPIC_CUSTOM_HEADERS` goes to the gateway too, so it must not hold a key of another service. `/status` shows what is in use.

### Codex

```toml
model_provider = "topology"

[model_providers.topology]
name = "Topology Gateway"
base_url = "https://gateway.example.com/v1"
wire_api = "responses"

[model_providers.topology.auth]
command = "topology"
args = ["token", "--gateway", "https://gateway.example.com"]
timeout_ms = 30000
refresh_interval_ms = 50000
```

### OpenCode

OpenCode cannot run a command for its key. The settings name a variable, which you fill at the start:

```sh
TOPOLOGY_TOKEN="$(topology token)" opencode -m topology/topology-auto
```

It keeps that token until it ends. When requests fail with 401, leave and start it again. The session stays: `opencode --continue`.

### Copilot

Copilot CLI is set up with variables only. `--write` creates a script that holds no secrets; load it in the profile of your shell with the line that the command prints. Unset the variables, or start a shell without the script, to use the models of GitHub again.

VS Code keeps the key of a *Custom Endpoint* model in its own secret store and cannot run a command. You can paste the output of `topology token` there, with the URL `https://gateway.example.com/v1/chat/completions`, but it stops working when the token ends. This was not tested. For VS Code, a gateway with `allowAPIKeyFallback: true` and an API key is the practical way.

### Cline

```sh
OPENAI_API_KEY="$(topology token)" cline -P openai-compatible
```

As with OpenCode, start it again when the token ends. Do not use `cline auth` or `cline --key`: they save the token in the file of Cline. Cline has only one *OpenAI Compatible* provider. If you use it for something else, `configure` refuses to replace it. The extension for VS Code keeps its key itself and has the limits of Copilot in VS Code.

## Troubleshooting

| Message | Reason |
|---|---|
| `the gateway does not offer single sign-on` | `spec.gatewayAuth.oidc` is not enabled. |
| `the gateway needs a token for the audience ...` | The provider does not put the audience in the tokens of this client. |
| `the identity provider calls itself ...` | The issuer of the gateway differs from the one in the discovery document. |
| `the endpoint "messages" ... is off at this gateway` | Set `spec.endpoints.messages: true` (or `responses`). |
| `has a host with characters other than ...` | Write the internationalised name in its `xn--` form. |
| `there is no session for ...` | `logout` got the URL of another gateway. The message lists those with a session. |
| `wrong state` | The browser answered an older login. Start again. |

Error messages never contain tokens. Long words in the messages of a server and of the network are replaced by `[withheld]`, because they could be one.
