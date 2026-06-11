# poclaw

A tiny single-binary AI agent for the **Pomera DM200** (the King Jim pocket
digital-memo that runs Debian on an ARMv7 Rockchip RK3128). Inspired by
[sipeed/picoclaw](https://github.com/sipeed/picoclaw).

`poclaw` runs *on* the Pomera, has no runtime dependencies, and talks to an
OpenAI-compatible LLM endpoint — built and tested against
[**DS4 / DwarfStar4**](https://github.com/antirez/ds4) (DeepSeek V4 Flash) running on a
Mac Studio and reached over Tailscale. It can run shell commands and read/write
files on the device via tool-calling, so you can drive the whole machine by
talking to it.

```
$ poclaw "SDカードの空き容量を調べて日本語で1行で"
  [tool] run_shell {"command":"df -h /mnt/sd | tail -1"}
SDカード(/mnt/sd)の空きは 2.0G（使用率 1%）です。
```

## Why

The Pomera is a battery-powered box with a real keyboard and always-on
Tailscale — a fun "pocket Linux." `poclaw` turns it into a pocket agent terminal
whose brain is a big local model on a beefier machine elsewhere on your tailnet.

## Two implementations

| File | Language | Notes |
|------|----------|-------|
| `main.go` | Go | **Recommended.** Compiles to a single static binary, zero runtime deps. |
| `poclaw.py` | Python 3 | Same agent, stdlib only (`urllib` + `subprocess`). Handy if you can't cross-compile. |

Both share the same design: an OpenAI function-calling **agent loop** with three
tools — `run_shell`, `read_file`, `write_file`.

## Build (Go) and deploy to the Pomera

Cross-compile on any machine with Go, then copy the one binary over:

```bash
GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 \
  go build -ldflags="-s -w" -o poclaw .

scp poclaw pomera@<pomera-host>:/home/pomera/
# on the Pomera:
sudo install -m 755 ~/poclaw /usr/local/bin/poclaw
```

Or use the helper:

```bash
./build.sh           # produces ./poclaw (linux/arm v7)
```

### Python alternative

No build needed — just copy `poclaw.py` and run it with the Pomera's `python3`:

```bash
scp poclaw.py pomera@<pomera-host>:/home/pomera/
ssh pomera@<pomera-host> 'python3 ~/poclaw.py "hello"'
```

## Configure

On first run poclaw writes `~/.poclaw/config.json`. Point `api_base` at your
own OpenAI-compatible endpoint and set the `model`:

```json
{
  "api_base": "http://<server>:<port>/v1",
  "api_key": "any-string",
  "model": "deepseek-v4-flash",
  "max_tokens": 2048,
  "temperature": 0.3,
  "max_tool_steps": 8,
  "system": "You are poclaw, a tiny helpful agent ..."
}
```

`api_key` is sent as a Bearer token; DS4 accepts any string.

## Usage

```bash
poclaw                 # interactive REPL (keeps conversation history)
poclaw "do a thing"    # one-shot
```

REPL commands: `/tools` list tools · `/reset` clear history · `/exit` quit.

## Exposing a localhost-only server to your tailnet (`deploy/`)

DS4 binds to `127.0.0.1` by default, so the Pomera can't reach it directly. The
`deploy/` folder has a zero-dependency TCP forwarder that re-exposes it on the
host's **Tailscale IP only** (not the LAN), plus a macOS launchd job to keep it
running across reboots:

- `deploy/ds4_tailproxy.py` — forwards `<tailscale-ip>:8090 → 127.0.0.1:8080`
  (edit the two address tuples at the top for your setup; has bind-retry so it
  survives reboots before Tailscale is up).
- `deploy/com.shi3z.ds4tailproxy.plist` — LaunchAgent (`RunAtLoad` + `KeepAlive`).

```bash
cp deploy/ds4_tailproxy.py ~/ds4_tailproxy.py
cp deploy/com.shi3z.ds4tailproxy.plist ~/Library/LaunchAgents/
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.shi3z.ds4tailproxy.plist
```

(If your server can bind directly to the Tailscale interface, you don't need
this proxy at all.)

## License

See [LICENSE](LICENSE).
