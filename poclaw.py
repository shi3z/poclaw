#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
poclaw — a tiny agent for the Pomera DM200, inspired by sipeed/picoclaw.
Talks to any OpenAI-compatible chat endpoint: DS4 (DwarfStar4 / DeepSeek V4 Flash),
Ollama, vLLM, LM Studio, etc. Switch backends via config, env vars, or CLI flags.
Streaming on by default. Zero dependencies: Python 3 stdlib only.

Usage:
  poclaw [flags] ["one-shot prompt"]
  poclaw                       interactive REPL

Flags:
  -b, --backend NAME           use a named backend (e.g. ds4, ollama)
      --api-base URL           override endpoint base URL (…/v1)
      --api-key KEY            override API key
  -m, --model NAME             override model
      --stream / --no-stream   force streaming on/off
      --list                   list configured backends and exit
  -h, --help                   show help

Env: POCLAW_BACKEND, POCLAW_API_BASE, POCLAW_API_KEY, POCLAW_MODEL
Config: ~/.poclaw/config.json
REPL: /backend [name]  /model NAME  /stream on|off  /config  /tools  /reset  /exit
"""
import json, os, sys, subprocess, urllib.request, urllib.error

CONFIG_PATH = os.path.expanduser("~/.poclaw/config.json")

DEFAULT_CONFIG = {
    "active": "ds4",
    "stream": True,
    "show_thinking": True,
    "max_tokens": 2048,
    "temperature": 0.3,
    "max_tool_steps": 8,
    "system": (
        "You are poclaw, a tiny helpful agent running ON a Pomera DM200 "
        "(Debian 11, ARMv7, 1GB RAM). You can run shell commands and read/write "
        "files through the provided tools to inspect and operate this machine. "
        "Prefer one focused tool call at a time. Keep answers concise. "
        "When the user writes Japanese, answer in Japanese."
    ),
    "backends": {
        "ds4": {
            "api_base": "http://100.75.236.123:8090/v1",
            "api_key": "dsv4-local",
            "model": "deepseek-v4-flash",
        },
        "ollama": {
            "api_base": "http://localhost:11434/v1",
            "api_key": "ollama",
            "model": "qwen2.5-coder:32b",
        },
    },
}

DIM = "\033[2m"; CYAN = "\033[36m"; GREEN = "\033[32m"; RED = "\033[31m"; BOLD = "\033[1m"; RST = "\033[0m"


# ---------- config ----------
def write_config(cfg):
    os.makedirs(os.path.dirname(CONFIG_PATH), exist_ok=True)
    with open(CONFIG_PATH, "w") as f:
        json.dump(cfg, f, indent=2, ensure_ascii=False)


def load_config():
    if not os.path.exists(CONFIG_PATH):
        cfg = json.loads(json.dumps(DEFAULT_CONFIG))
        write_config(cfg)
        return cfg
    try:
        with open(CONFIG_PATH) as f:
            cfg = json.load(f)
    except Exception as e:
        print("config read error (%s), using defaults" % e)
        return json.loads(json.dumps(DEFAULT_CONFIG))
    # migrate legacy flat config -> backends
    if "backends" not in cfg and "api_base" in cfg:
        legacy = {k: cfg.get(k) for k in ("api_base", "api_key", "model")}
        cfg["backends"] = {"default": legacy, "ollama": DEFAULT_CONFIG["backends"]["ollama"]}
        cfg["active"] = "default"
        for k in ("api_base", "api_key", "model"):
            cfg.pop(k, None)
        write_config(cfg)
    for k, v in DEFAULT_CONFIG.items():
        cfg.setdefault(k, v)
    return cfg


def resolve_backend(cfg, ov):
    name = ov.get("backend") or os.getenv("POCLAW_BACKEND") or cfg.get("active")
    backends = cfg.get("backends", {})
    be = dict(backends.get(name) or (next(iter(backends.values())) if backends else {}))
    if not backends.get(name) and backends:
        name = next(iter(backends.keys()))
    be["api_base"] = ov.get("api_base") or os.getenv("POCLAW_API_BASE") or be.get("api_base", "")
    be["api_key"] = ov.get("api_key") or os.getenv("POCLAW_API_KEY") or be.get("api_key", "")
    be["model"] = ov.get("model") or os.getenv("POCLAW_MODEL") or be.get("model", "")
    return be, name


# ---------- tools ----------
TOOLS = [
    {"type": "function", "function": {
        "name": "run_shell",
        "description": "Run a shell command on the Pomera and return its combined stdout+stderr. Use for inspecting the system, files, packages, network, etc.",
        "parameters": {"type": "object", "properties": {
            "command": {"type": "string", "description": "The shell command to execute"}},
            "required": ["command"]}}},
    {"type": "function", "function": {
        "name": "read_file",
        "description": "Read a UTF-8 text file and return its contents (truncated if large).",
        "parameters": {"type": "object", "properties": {
            "path": {"type": "string", "description": "Path to the file (~ expands to home)"}},
            "required": ["path"]}}},
    {"type": "function", "function": {
        "name": "write_file",
        "description": "Create or overwrite a text file with the given content.",
        "parameters": {"type": "object", "properties": {
            "path": {"type": "string"},
            "content": {"type": "string"}},
            "required": ["path", "content"]}}},
]

MAX_OUT = 4000


def t_run_shell(args):
    cmd = args.get("command", "")
    if not cmd:
        return "(error: empty command)"
    try:
        p = subprocess.run(cmd, shell=True, stdout=subprocess.PIPE,
                           stderr=subprocess.STDOUT, timeout=60)
        out = p.stdout.decode("utf-8", "replace")
        if len(out) > MAX_OUT:
            out = out[:MAX_OUT] + "\n...[truncated]"
        return out if out.strip() else "(no output, exit code %d)" % p.returncode
    except subprocess.TimeoutExpired:
        return "(command timed out after 60s)"
    except Exception as e:
        return "(error: %s)" % e


def t_read_file(args):
    try:
        with open(os.path.expanduser(args["path"]), "r", errors="replace") as f:
            data = f.read()
        if len(data) > MAX_OUT:
            data = data[:MAX_OUT] + "\n...[truncated]"
        return data
    except Exception as e:
        return "(error: %s)" % e


def t_write_file(args):
    try:
        path = os.path.expanduser(args["path"])
        content = args.get("content", "")
        d = os.path.dirname(path)
        if d:
            os.makedirs(d, exist_ok=True)
        with open(path, "w") as f:
            f.write(content)
        return "wrote %d bytes to %s" % (len(content), path)
    except Exception as e:
        return "(error: %s)" % e


DISPATCH = {"run_shell": t_run_shell, "read_file": t_read_file, "write_file": t_write_file}


# ---------- llm ----------
def _request(be, cfg, messages, stream):
    body = {
        "model": be["model"],
        "messages": messages,
        "tools": TOOLS,
        "tool_choice": "auto",
        "max_tokens": cfg["max_tokens"],
        "temperature": cfg["temperature"],
        "stream": stream,
    }
    headers = {"Content-Type": "application/json"}
    if be.get("api_key"):
        headers["Authorization"] = "Bearer " + str(be["api_key"])
    return urllib.request.Request(
        be["api_base"].rstrip("/") + "/chat/completions",
        data=json.dumps(body).encode("utf-8"), headers=headers, method="POST")


def call_blocking(be, cfg, messages):
    req = _request(be, cfg, messages, False)
    with urllib.request.urlopen(req, timeout=300) as r:
        data = json.loads(r.read().decode("utf-8"))
    if data.get("error"):
        raise RuntimeError(data["error"].get("message", "error"))
    return data["choices"][0]["message"]


def fetch_models(be):
    headers = {}
    if be.get("api_key"):
        headers["Authorization"] = "Bearer " + str(be["api_key"])
    req = urllib.request.Request(be["api_base"].rstrip("/") + "/models", headers=headers)
    with urllib.request.urlopen(req, timeout=30) as r:
        data = json.loads(r.read().decode("utf-8"))
    return sorted(m.get("id", "") for m in data.get("data", []))


def call_streaming(be, cfg, messages, on_reasoning, on_content):
    """Stream SSE: on_reasoning(delta) for thinking, on_content(delta) for the
    answer. Returns the assembled assistant message (content + tool_calls)."""
    req = _request(be, cfg, messages, True)
    content = []
    tool_acc = {}   # index -> {id, name, arguments}
    order = []
    with urllib.request.urlopen(req, timeout=300) as r:
        for raw in r:
            line = raw.decode("utf-8", "replace").strip()
            if not line.startswith("data:"):
                continue
            payload = line[len("data:"):].strip()
            if payload == "[DONE]":
                break
            try:
                chunk = json.loads(payload)
            except Exception:
                continue
            ch = chunk.get("choices") or []
            if not ch:
                continue
            d = ch[0].get("delta", {})
            if d.get("reasoning_content"):
                on_reasoning(d["reasoning_content"])
            elif d.get("reasoning"):
                on_reasoning(d["reasoning"])
            if d.get("content"):
                content.append(d["content"])
                on_content(d["content"])
            for tc in d.get("tool_calls", []) or []:
                idx = tc.get("index", 0)
                acc = tool_acc.get(idx)
                if acc is None:
                    acc = {"id": "", "name": "", "arguments": ""}
                    tool_acc[idx] = acc
                    order.append(idx)
                if tc.get("id"):
                    acc["id"] = tc["id"]
                fn = tc.get("function", {})
                if fn.get("name"):
                    acc["name"] = fn["name"]
                acc["arguments"] += fn.get("arguments", "") or ""
    msg = {"role": "assistant", "content": "".join(content)}
    if order:
        msg["tool_calls"] = [{
            "id": tool_acc[i]["id"], "type": "function",
            "function": {"name": tool_acc[i]["name"], "arguments": tool_acc[i]["arguments"]},
        } for i in sorted(order)]
    return msg


def print_tool_result(result):
    result = result.rstrip("\n")
    if not result:
        return
    for ln in result.split("\n"):
        print("%s  │ %s%s" % (DIM, ln, RST))


def converse(label, be, cfg, messages):
    answer = "%s%s>%s" % (GREEN, label, RST)
    for _ in range(cfg["max_tool_steps"]):
        state = {"think": False, "ans": False}
        try:
            if cfg.get("stream"):
                def on_reasoning(s):
                    if not cfg.get("show_thinking"):
                        return
                    if not state["think"]:
                        sys.stdout.write("%s🤔 " % DIM); state["think"] = True
                    sys.stdout.write(s); sys.stdout.flush()

                def on_content(s):
                    if state["think"]:
                        sys.stdout.write(RST + "\n"); state["think"] = False
                    if not state["ans"]:
                        sys.stdout.write(answer + " "); state["ans"] = True
                    sys.stdout.write(s); sys.stdout.flush()
                msg = call_streaming(be, cfg, messages, on_reasoning, on_content)
                if state["think"]:
                    sys.stdout.write(RST + "\n")
                if state["ans"]:
                    sys.stdout.write("\n")
            else:
                msg = call_blocking(be, cfg, messages)
        except urllib.error.URLError as e:
            print("%s接続エラー: %s%s" % (RED, e, RST)); return messages
        except Exception as e:
            print("%sエラー: %s%s" % (RED, e, RST)); return messages

        if not cfg.get("stream") and cfg.get("show_thinking"):
            r = msg.get("reasoning_content") or msg.get("reasoning")
            if r:
                print("%s🤔 %s%s" % (DIM, r, RST))
        asst = {"role": "assistant", "content": msg.get("content") or ""}
        if msg.get("tool_calls"):
            asst["tool_calls"] = msg["tool_calls"]
        messages.append(asst)
        if not msg.get("tool_calls"):
            if not cfg.get("stream"):
                print("%s %s" % (answer, asst["content"]))
            return messages
        for tc in msg["tool_calls"]:
            fn = tc.get("function", {}).get("name", "")
            raw = tc.get("function", {}).get("arguments") or "{}"
            try:
                a = json.loads(raw)
            except Exception:
                a = {}
            shown = raw if len(raw) <= 100 else raw[:100] + "…"
            print("%s  [tool] %s %s%s" % (DIM, fn, shown, RST))
            result = DISPATCH.get(fn, lambda _a: "(unknown tool)")(a)
            print_tool_result(result)
            messages.append({"role": "tool", "tool_call_id": tc.get("id", ""), "content": result})
    print("%s(stopped: reached max tool steps)%s" % (DIM, RST))
    return messages


# ---------- CLI ----------
def parse_args(argv):
    ov = {}
    one_shot, do_list, do_help = [], False, False
    i = 0
    while i < len(argv):
        a = argv[i]
        def nxt():
            return argv[i + 1] if i + 1 < len(argv) else ""
        if a in ("--backend", "-b"):
            ov["backend"] = nxt(); i += 1
        elif a.startswith("--backend="):
            ov["backend"] = a.split("=", 1)[1]
        elif a == "--api-base":
            ov["api_base"] = nxt(); i += 1
        elif a.startswith("--api-base="):
            ov["api_base"] = a.split("=", 1)[1]
        elif a == "--api-key":
            ov["api_key"] = nxt(); i += 1
        elif a.startswith("--api-key="):
            ov["api_key"] = a.split("=", 1)[1]
        elif a in ("--model", "-m"):
            ov["model"] = nxt(); i += 1
        elif a.startswith("--model="):
            ov["model"] = a.split("=", 1)[1]
        elif a == "--stream":
            ov["stream"] = True
        elif a == "--no-stream":
            ov["stream"] = False
        elif a == "--think":
            ov["think"] = True
        elif a == "--no-think":
            ov["think"] = False
        elif a in ("--list", "--list-backends"):
            do_list = True
        elif a in ("--help", "-h"):
            do_help = True
        else:
            one_shot = argv[i:]
            break
        i += 1
    return ov, " ".join(one_shot), do_list, do_help


def list_backends(cfg, active):
    for n in sorted(cfg.get("backends", {})):
        be = cfg["backends"][n]
        mark = "* " if n == active else "  "
        print("%s%-10s %s  (%s)" % (mark, n, be.get("model", ""), be.get("api_base", "")))


def main():
    ov, one_shot, do_list, do_help = parse_args(sys.argv[1:])
    if do_help:
        print(__doc__.strip()); return
    cfg = load_config()
    if "stream" in ov:
        cfg["stream"] = ov["stream"]
    if "think" in ov:
        cfg["show_thinking"] = ov["think"]
    be, active = resolve_backend(cfg, ov)
    if do_list:
        list_backends(cfg, active); return
    if not be.get("api_base"):
        print("%sconfig error: no api_base for backend %s%s" % (RED, active, RST)); sys.exit(1)

    if one_shot:
        messages = [{"role": "system", "content": cfg["system"]},
                    {"role": "user", "content": one_shot}]
        converse(active, be, cfg, messages)
        return

    # arrow-key history & line editing (stdlib readline); persisted to ~/.poclaw/history
    try:
        import readline, atexit
        histfile = os.path.expanduser("~/.poclaw/history")
        try:
            readline.read_history_file(histfile)
        except Exception:
            pass
        atexit.register(lambda: readline.write_history_file(histfile))
    except Exception:
        pass

    messages = [{"role": "system", "content": cfg["system"]}]
    print("%spoclaw%s (py) → [%s] %s @ %s  (stream %s)" %
          (BOLD, RST, active, be["model"], be["api_base"], "on" if cfg.get("stream") else "off"))
    print("一行で話しかけてください（↑↓で履歴）。 /backend /models /model /stream /think /config /tools /reset /exit")
    while True:
        try:
            user = input("%syou>%s " % (CYAN, RST)).strip()
        except (EOFError, KeyboardInterrupt):
            print(); break
        if not user:
            continue
        if user.startswith("/"):
            parts = user.split()
            cmd = parts[0]
            if cmd in ("/exit", "/quit"):
                break
            elif cmd == "/reset":
                messages = [{"role": "system", "content": cfg["system"]}]
                print("(履歴をクリアしました)")
            elif cmd == "/tools":
                for t in TOOLS:
                    f = t["function"]
                    print("  - %s: %s" % (f["name"], f["description"]))
            elif cmd == "/config":
                print("  backend=%s  model=%s  api_base=%s  stream=%s" %
                      (active, be["model"], be["api_base"], cfg.get("stream")))
            elif cmd == "/models":
                try:
                    ms = fetch_models(be)
                except Exception as e:
                    print("%sモデル取得失敗: %s%s" % (RED, e, RST)); ms = None
                if ms is not None:
                    if not ms:
                        print("  (モデルが返りませんでした)")
                    for m in ms:
                        print("%s%s" % ("* " if m == be["model"] else "  ", m))
                    print("%s  (/model <名前> で切替)%s" % (DIM, RST))
            elif cmd == "/backend":
                if len(parts) < 2:
                    list_backends(cfg, active)
                elif parts[1] in cfg.get("backends", {}):
                    active = parts[1]
                    be, _ = resolve_backend(cfg, {"backend": active})
                    print("(backend → %s: %s @ %s)" % (active, be["model"], be["api_base"]))
                else:
                    print("%s不明なbackend: %s%s" % (RED, parts[1], RST))
            elif cmd == "/model":
                if len(parts) >= 2:
                    be["model"] = parts[1]; print("(model → %s)" % be["model"])
                else:
                    print("  model=%s" % be["model"])
            elif cmd == "/stream":
                if len(parts) >= 2:
                    cfg["stream"] = parts[1] in ("on", "true")
                print("  stream=%s" % cfg.get("stream"))
            elif cmd == "/think":
                if len(parts) >= 2:
                    cfg["show_thinking"] = parts[1] in ("on", "true")
                print("  show_thinking=%s" % cfg.get("show_thinking"))
            else:
                print("%s不明なコマンド: %s%s" % (RED, cmd, RST))
            continue
        messages.append({"role": "user", "content": user})
        if not cfg.get("stream"):
            print("%s  …考え中…%s" % (DIM, RST))
        messages = converse(active, be, cfg, messages)


if __name__ == "__main__":
    main()
