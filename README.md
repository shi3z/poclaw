# poclaw

A tiny single-binary AI agent for the **Pomera DM200** — the King Jim pocket
digital-memo that runs Debian on an ARMv7 Rockchip RK3128. Inspired by
[sipeed/picoclaw](https://github.com/sipeed/picoclaw).

`poclaw` runs *on* the Pomera, has no runtime dependencies, and talks to **any
OpenAI-compatible chat endpoint** — DS4 / DwarfStar4, Ollama, vLLM, LM Studio,
llama.cpp, etc. It can run shell commands and read/write files on the device via
tool-calling, so you can drive the whole machine by talking to it. Responses
**stream** token-by-token, and you can **switch backends** on the fly.

```
$ poclaw "SDカードの空き容量を調べて日本語で1行で"
  [tool] run_shell {"command":"df -h /mnt/sd | tail -1"}
SDカード(/mnt/sd)の空きは 2.0G（使用率 1%）です。
```

---

## Contents

- [Two implementations](#two-implementations)
- [Install](#install)
- [Backends — DS4, Ollama, anything OpenAI-compatible](#backends)
- [Usage](#usage)
- [Configuration](#configuration)
- [Streaming](#streaming)
- [Exposing a localhost-only server to your tailnet](#exposing-a-localhost-only-server-to-your-tailnet)

---

## Two implementations

| File | Language | Notes |
|------|----------|-------|
| `main.go` | Go | **Recommended.** Compiles to a single static binary, zero runtime deps. |
| `poclaw.py` | Python 3 | Same agent, stdlib only (`urllib` + `subprocess`). No build step. |

Both share one design: an OpenAI function-calling **agent loop** with three
tools — `run_shell`, `read_file`, `write_file` — plus streaming and multi-backend
config.

## Install

### Go (recommended) — cross-compile and copy one binary

```bash
./build.sh                    # or: GOOS=linux GOARCH=arm GOARM=7 go build -ldflags="-s -w" -o poclaw .
scp poclaw pomera@<host>:/home/pomera/
ssh pomera@<host> 'sudo install -m 755 ~/poclaw /usr/local/bin/poclaw'
```

`build.sh` targets the Pomera (`linux/arm`, `GOARM=7`).

### Python — no build

```bash
scp poclaw.py pomera@<host>:/home/pomera/
ssh pomera@<host> 'python3 ~/poclaw.py "hello"'
```

## Backends

poclaw speaks the OpenAI `/v1/chat/completions` protocol, so any compatible
server works. Backends are **named entries** in the config; you pick one with the
`active` field, a CLI flag, an env var, or a REPL command.

```bash
poclaw --list                 # list configured backends (* = active)
poclaw -b ollama "hello"      # use the 'ollama' backend for this run
poclaw                        # REPL, then: /backend ollama
```

### DS4 / DwarfStar4

[DS4](https://github.com/antirez/ds4) is a local DeepSeek V4 Flash inference
engine with an OpenAI/Anthropic-compatible API. Point a backend at it:

```json
{ "api_base": "http://<host>:8080/v1", "api_key": "dsv4-local", "model": "deepseek-v4-flash" }
```

(If DS4 is bound to `127.0.0.1`, see [the tailnet proxy](#exposing-a-localhost-only-server-to-your-tailnet).)

### Ollama — on any machine

Ollama exposes an OpenAI-compatible API at `:11434/v1`. Point a backend at the
machine running it:

```json
{ "api_base": "http://<ollama-host>:11434/v1", "api_key": "ollama", "model": "llama3.1" }
```

- For a **remote** Ollama, set `OLLAMA_HOST=0.0.0.0:11434` on that machine (or
  put a TCP proxy in front — see `deploy/`) so it's reachable over your network /
  tailnet, then use its IP in `api_base`.
- **Use a tool-capable model.** Function-calling needs a model whose Ollama
  template supports tools (e.g. `llama3.1`, `qwen3`, `mistral-nemo`,
  `command-r`, or LiquidAI's tiny **`LiquidAI/lfm2.5-1.2b-instruct`**). Pure
  *coding* or *base* models (e.g. `qwen2.5-coder`) may emit tool calls as plain
  text instead of structured `tool_calls`, so the agent can't act on them.
- **Tiny on-device models:** [LFM2.5](https://ollama.com/LiquidAI) (`lfm2.5-350m`,
  `lfm2.5-1.2b-instruct`) runs in under 1 GB and does tool-calling — a good fit
  when you want the brain on a small box too. `ollama pull LiquidAI/lfm2.5-1.2b-instruct`.

Quick switch without editing config:

```bash
poclaw --api-base http://192.168.1.50:11434/v1 --api-key ollama -m llama3.1 "..."
```

### Any other OpenAI-compatible server

vLLM, LM Studio, llama.cpp `server`, LiteLLM, OpenRouter, OpenAI itself — just set
`api_base`, `api_key`, and `model`.

## Usage

```bash
poclaw                         # interactive REPL (streams, keeps history)
poclaw "do a thing"            # one-shot
```

**Flags**

```
-b, --backend NAME           use a named backend from config
    --api-base URL           override the endpoint base URL (…/v1)
    --api-key KEY            override the API key
-m, --model NAME             override the model
    --stream / --no-stream   force streaming on/off
    --list                   list configured backends and exit
-h, --help                   help
```

**Env overrides:** `POCLAW_BACKEND`, `POCLAW_API_BASE`, `POCLAW_API_KEY`, `POCLAW_MODEL`

**REPL commands:** `/backend [name]` · `/models` (list models the server offers) · `/model NAME` · `/stream on|off` · `/config` · `/tools` · `/reset` · `/exit`

In the REPL, **↑/↓ recall previous prompts** (history is saved to
`~/.poclaw/history`), and ←/→, Home/End, and Backspace/Delete edit the line.

**Precedence** (highest wins): CLI flag → env var → active backend in config.

## Configuration

On first run poclaw writes `~/.poclaw/config.json`. See
[`config.example.json`](config.example.json) for the full shape:

```json
{
  "active": "ds4",
  "stream": true,
  "max_tokens": 2048,
  "temperature": 0.3,
  "max_tool_steps": 8,
  "system": "You are poclaw, ...",
  "backends": {
    "ds4":    { "api_base": "http://<host>:8080/v1",  "api_key": "dsv4-local", "model": "deepseek-v4-flash" },
    "ollama": { "api_base": "http://<host>:11434/v1", "api_key": "ollama",     "model": "llama3.1" }
  }
}
```

`api_key` is sent as a Bearer token (DS4/Ollama accept any string). An older
flat config (`api_base`/`model` at top level) is **migrated automatically** into
a `default` backend on first run of this version.

## Streaming

Streaming is on by default — assistant text prints token-by-token, and tool
calls fire as soon as they're complete. Turn it off with `--no-stream`,
`"stream": false` in config, or `/stream off` in the REPL.

## Exposing a localhost-only server to your tailnet

Some servers (DS4 by default) bind to `127.0.0.1`, so the Pomera can't reach
them directly. `deploy/` has a zero-dependency TCP forwarder that re-exposes a
local port on the host's **Tailscale IP only** (not the whole LAN), plus a macOS
launchd job to keep it running across reboots:

- `deploy/ds4_tailproxy.py` — forwards `<tailscale-ip>:8090 → 127.0.0.1:8080`
  (edit the two address tuples at the top; has bind-retry so it survives reboots
  before Tailscale is up). The same script trivially adapts to Ollama
  (`…:11434`).
- `deploy/com.shi3z.ds4tailproxy.plist` — LaunchAgent (`RunAtLoad` + `KeepAlive`).

```bash
cp deploy/ds4_tailproxy.py ~/ds4_tailproxy.py
cp deploy/com.shi3z.ds4tailproxy.plist ~/Library/LaunchAgents/
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.shi3z.ds4tailproxy.plist
```

(If your server can bind directly to the right interface, you don't need this.)

## License

See [LICENSE](LICENSE).
