#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
poclaw — a tiny agent for the Pomera DM200, inspired by sipeed/picoclaw.
Talks to a DS4 (DwarfStar4 / DeepSeek V4 Flash) OpenAI-compatible server.
Zero dependencies: Python 3 standard library only (urllib + subprocess).

Usage:
  poclaw                 interactive REPL
  poclaw "質問やタスク"   one-shot
Commands inside the REPL:
  /reset   clear conversation history
  /tools   list available tools
  /exit    quit
"""
import json, os, sys, subprocess, urllib.request, urllib.error

CONFIG_PATH = os.path.expanduser("~/.poclaw/config.json")

DEFAULT_CONFIG = {
    "api_base": "http://100.75.236.123:8090/v1",
    "api_key": "dsv4-local",
    "model": "deepseek-v4-flash",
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
}

# ---------- config ----------
def load_config():
    if os.path.exists(CONFIG_PATH):
        try:
            with open(CONFIG_PATH) as f:
                cfg = json.load(f)
        except Exception as e:
            print("config read error (%s), using defaults" % e)
            cfg = {}
    else:
        cfg = {}
        os.makedirs(os.path.dirname(CONFIG_PATH), exist_ok=True)
        with open(CONFIG_PATH, "w") as f:
            json.dump(DEFAULT_CONFIG, f, indent=2, ensure_ascii=False)
    for k, v in DEFAULT_CONFIG.items():
        cfg.setdefault(k, v)
    return cfg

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
def call_llm(cfg, messages):
    body = {
        "model": cfg["model"],
        "messages": messages,
        "tools": TOOLS,
        "tool_choice": "auto",
        "max_tokens": cfg["max_tokens"],
        "temperature": cfg["temperature"],
        "stream": False,
    }
    req = urllib.request.Request(
        cfg["api_base"].rstrip("/") + "/chat/completions",
        data=json.dumps(body).encode("utf-8"),
        headers={"Content-Type": "application/json",
                 "Authorization": "Bearer " + str(cfg.get("api_key", "x"))},
        method="POST")
    with urllib.request.urlopen(req, timeout=300) as r:
        return json.loads(r.read().decode("utf-8"))

DIM = "\033[2m"; CYAN = "\033[36m"; GREEN = "\033[32m"; RED = "\033[31m"; BOLD = "\033[1m"; RST = "\033[0m"

def run_agent(cfg, messages):
    for _ in range(cfg["max_tool_steps"]):
        resp = call_llm(cfg, messages)
        msg = resp["choices"][0]["message"]
        # normalize: keep only fields the API expects on the way back
        asst = {"role": "assistant", "content": msg.get("content") or ""}
        if msg.get("tool_calls"):
            asst["tool_calls"] = msg["tool_calls"]
        messages.append(asst)
        tcs = msg.get("tool_calls")
        if not tcs:
            return asst["content"]
        for tc in tcs:
            fn = tc.get("function", {}).get("name", "")
            raw = tc.get("function", {}).get("arguments") or "{}"
            try:
                a = json.loads(raw)
            except Exception:
                a = {}
            shown = json.dumps(a, ensure_ascii=False)
            if len(shown) > 100:
                shown = shown[:100] + "…"
            print("%s  [tool] %s %s%s" % (DIM, fn, shown, RST))
            result = DISPATCH.get(fn, lambda _a: "(unknown tool)")(a)
            messages.append({"role": "tool",
                             "tool_call_id": tc.get("id", ""),
                             "content": result})
    return "(stopped: reached max tool steps)"

def main():
    cfg = load_config()
    messages = [{"role": "system", "content": cfg["system"]}]
    if len(sys.argv) > 1:  # one-shot
        messages.append({"role": "user", "content": " ".join(sys.argv[1:])})
        try:
            print(run_agent(cfg, messages))
        except Exception as e:
            print("%serror: %s%s" % (RED, e, RST))
        return
    print("%spoclaw%s → %s @ %s" % (BOLD, RST, cfg["model"], cfg["api_base"]))
    print("一行で話しかけてください。 /tools 一覧  /reset 履歴クリア  /exit 終了\n")
    while True:
        try:
            user = input("%syou>%s " % (CYAN, RST)).strip()
        except (EOFError, KeyboardInterrupt):
            print(); break
        if not user:
            continue
        if user in ("/exit", "/quit"):
            break
        if user == "/reset":
            messages = [{"role": "system", "content": cfg["system"]}]
            print("(履歴をクリアしました)\n"); continue
        if user == "/tools":
            for t in TOOLS:
                f = t["function"]
                print("  - %s: %s" % (f["name"], f["description"]))
            print(); continue
        messages.append({"role": "user", "content": user})
        print("%s  …考え中…%s" % (DIM, RST))
        try:
            reply = run_agent(cfg, messages)
        except urllib.error.URLError as e:
            print("%s接続エラー: %s%s\n" % (RED, e, RST)); continue
        except Exception as e:
            print("%sエラー: %s%s\n" % (RED, e, RST)); continue
        print("%sds4>%s %s\n" % (GREEN, RST, reply))

if __name__ == "__main__":
    main()
