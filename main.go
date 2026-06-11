// poclaw — a tiny single-binary agent for the Pomera DM200, inspired by sipeed/picoclaw.
// Talks to any OpenAI-compatible chat endpoint: DS4 (DwarfStar4 / DeepSeek V4 Flash),
// Ollama, vLLM, LM Studio, etc. Switch backends via config, env vars, or CLI flags.
// Streaming on by default. Pure Go standard library, no external deps.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ---------- config ----------

type Backend struct {
	APIBase string `json:"api_base"`
	APIKey  string `json:"api_key"`
	Model   string `json:"model"`
}

type Config struct {
	Active       string             `json:"active"`
	Stream       bool               `json:"stream"`
	ShowThinking bool               `json:"show_thinking"`
	MaxTokens    int                `json:"max_tokens"`
	Temperature  float64            `json:"temperature"`
	MaxToolSteps int                `json:"max_tool_steps"`
	System       string             `json:"system"`
	Backends     map[string]Backend `json:"backends"`
}

func defaultConfig() Config {
	return Config{
		Active:       "ds4",
		Stream:       true,
		ShowThinking: true,
		MaxTokens:    2048,
		Temperature:  0.3,
		MaxToolSteps: 8,
		System: "You are poclaw, a tiny helpful agent running ON a Pomera DM200 " +
			"(Debian 11, ARMv7, 1GB RAM). You can run shell commands and read/write " +
			"files through the provided tools to inspect and operate this machine. " +
			"Prefer one focused tool call at a time. Keep answers concise. " +
			"When the user writes Japanese, answer in Japanese.",
		Backends: map[string]Backend{
			"ds4": {
				APIBase: "http://100.75.236.123:8090/v1",
				APIKey:  "dsv4-local",
				Model:   "deepseek-v4-flash",
			},
			"ollama": {
				APIBase: "http://localhost:11434/v1",
				APIKey:  "ollama",
				Model:   "qwen2.5-coder:32b",
			},
		},
	}
}

func configPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".poclaw", "config.json")
}

// loadConfig reads ~/.poclaw/config.json, migrating the old flat format
// ({api_base,api_key,model} at top level) into a "default" backend.
func loadConfig() Config {
	cfg := defaultConfig()
	p := configPath()
	b, err := os.ReadFile(p)
	if err != nil {
		writeConfig(cfg)
		return cfg
	}
	// migration: detect legacy flat config
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(b, &raw)
	if _, hasBackends := raw["backends"]; !hasBackends {
		if _, hasBase := raw["api_base"]; hasBase {
			var legacy Backend
			_ = json.Unmarshal(b, &legacy)
			_ = json.Unmarshal(b, &cfg) // pick up shared fields (system, temperature, ...)
			cfg.Backends = map[string]Backend{"default": legacy, "ollama": defaultConfig().Backends["ollama"]}
			cfg.Active = "default"
			writeConfig(cfg)
			return cfg
		}
	}
	_ = json.Unmarshal(b, &cfg)
	if cfg.Backends == nil {
		cfg.Backends = defaultConfig().Backends
	}
	return cfg
}

func writeConfig(cfg Config) {
	p := configPath()
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if b, err := json.MarshalIndent(cfg, "", "  "); err == nil {
		_ = os.WriteFile(p, b, 0o644)
	}
}

// resolveBackend picks the active backend and applies env + CLI overrides.
func resolveBackend(cfg Config, ov override) (Backend, string, error) {
	name := cfg.Active
	if v := os.Getenv("POCLAW_BACKEND"); v != "" {
		name = v
	}
	if ov.backend != "" {
		name = ov.backend
	}
	be, ok := cfg.Backends[name]
	if !ok {
		// fall back to any backend so explicit api-base overrides still work
		for k, v := range cfg.Backends {
			name, be = k, v
			break
		}
	}
	// env overrides
	if v := os.Getenv("POCLAW_API_BASE"); v != "" {
		be.APIBase = v
	}
	if v := os.Getenv("POCLAW_API_KEY"); v != "" {
		be.APIKey = v
	}
	if v := os.Getenv("POCLAW_MODEL"); v != "" {
		be.Model = v
	}
	// CLI overrides (highest priority)
	if ov.apiBase != "" {
		be.APIBase = ov.apiBase
	}
	if ov.apiKey != "" {
		be.APIKey = ov.apiKey
	}
	if ov.model != "" {
		be.Model = ov.model
	}
	if be.APIBase == "" {
		return be, name, fmt.Errorf("no api_base for backend %q", name)
	}
	return be, name, nil
}

// ---------- chat types (OpenAI-compatible) ----------

type ToolCall struct {
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type Message struct {
	Role             string     `json:"role"`
	Content          string     `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	Reasoning        string     `json:"reasoning,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
}

type chatRequest struct {
	Model       string    `json:"model"`
	Messages    []Message `json:"messages"`
	Tools       []Tool    `json:"tools"`
	ToolChoice  string    `json:"tool_choice"`
	MaxTokens   int       `json:"max_tokens"`
	Temperature float64   `json:"temperature"`
	Stream      bool      `json:"stream"`
}

type chatResponse struct {
	Choices []struct {
		Message Message `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// streaming chunk
type deltaToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content          string          `json:"content"`
			ReasoningContent string          `json:"reasoning_content"`
			Reasoning        string          `json:"reasoning"`
			ToolCalls        []deltaToolCall `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
}

// ---------- tools ----------

type Tool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string      `json:"name"`
		Description string      `json:"description"`
		Parameters  interface{} `json:"parameters"`
	} `json:"function"`
}

func mkTool(name, desc string, params interface{}) Tool {
	var t Tool
	t.Type = "function"
	t.Function.Name = name
	t.Function.Description = desc
	t.Function.Parameters = params
	return t
}

func obj(m map[string]interface{}) map[string]interface{} { return m }

var tools = []Tool{
	mkTool("run_shell",
		"Run a shell command on the Pomera and return its combined stdout+stderr. Use for inspecting the system, files, packages, network, etc.",
		obj(map[string]interface{}{
			"type": "object",
			"properties": obj(map[string]interface{}{
				"command": obj(map[string]interface{}{"type": "string", "description": "The shell command to execute"}),
			}),
			"required": []string{"command"},
		})),
	mkTool("read_file",
		"Read a UTF-8 text file and return its contents (truncated if large).",
		obj(map[string]interface{}{
			"type": "object",
			"properties": obj(map[string]interface{}{
				"path": obj(map[string]interface{}{"type": "string", "description": "Path to the file (~ expands to home)"}),
			}),
			"required": []string{"path"},
		})),
	mkTool("write_file",
		"Create or overwrite a text file with the given content.",
		obj(map[string]interface{}{
			"type": "object",
			"properties": obj(map[string]interface{}{
				"path":    obj(map[string]interface{}{"type": "string"}),
				"content": obj(map[string]interface{}{"type": "string"}),
			}),
			"required": []string{"path", "content"},
		})),
}

const maxOut = 4000

func expandHome(p string) string {
	if strings.HasPrefix(p, "~") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, p[1:])
	}
	return p
}

func truncate(s string) string {
	if len(s) > maxOut {
		return s[:maxOut] + "\n...[truncated]"
	}
	return s
}

func toolRunShell(args map[string]interface{}) string {
	cmd, _ := args["command"].(string)
	if cmd == "" {
		return "(error: empty command)"
	}
	c := exec.Command("sh", "-c", cmd)
	done := make(chan struct{})
	var out []byte
	var err error
	go func() { out, err = c.CombinedOutput(); close(done) }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		_ = c.Process.Kill()
		return "(command timed out after 60s)"
	}
	s := string(out)
	if strings.TrimSpace(s) == "" {
		if err != nil {
			return fmt.Sprintf("(no output, error: %v)", err)
		}
		return "(no output)"
	}
	return truncate(s)
}

func toolReadFile(args map[string]interface{}) string {
	p, _ := args["path"].(string)
	b, err := os.ReadFile(expandHome(p))
	if err != nil {
		return fmt.Sprintf("(error: %v)", err)
	}
	return truncate(string(b))
}

func toolWriteFile(args map[string]interface{}) string {
	p, _ := args["path"].(string)
	content, _ := args["content"].(string)
	full := expandHome(p)
	if d := filepath.Dir(full); d != "" {
		_ = os.MkdirAll(d, 0o755)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		return fmt.Sprintf("(error: %v)", err)
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(content), full)
}

func dispatch(name string, args map[string]interface{}) string {
	switch name {
	case "run_shell":
		return toolRunShell(args)
	case "read_file":
		return toolReadFile(args)
	case "write_file":
		return toolWriteFile(args)
	}
	return "(unknown tool: " + name + ")"
}

// ---------- llm ----------

const (
	dim   = "\033[2m"
	cyan  = "\033[36m"
	green = "\033[32m"
	red   = "\033[31m"
	bold  = "\033[1m"
	rst   = "\033[0m"
)

var (
	blockingClient = &http.Client{Timeout: 300 * time.Second}
	streamClient   = &http.Client{Timeout: 0} // no overall timeout for SSE
)

func buildRequest(be Backend, cfg Config, messages []Message, stream bool) (*http.Request, error) {
	reqBody := chatRequest{
		Model:       be.Model,
		Messages:    messages,
		Tools:       tools,
		ToolChoice:  "auto",
		MaxTokens:   cfg.MaxTokens,
		Temperature: cfg.Temperature,
		Stream:      stream,
	}
	b, _ := json.Marshal(reqBody)
	url := strings.TrimRight(be.APIBase, "/") + "/chat/completions"
	req, err := http.NewRequest("POST", url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if be.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+be.APIKey)
	}
	return req, nil
}

type modelsResp struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

// fetchModels lists model IDs the backend advertises at GET /v1/models.
func fetchModels(be Backend) ([]string, error) {
	url := strings.TrimRight(be.APIBase, "/") + "/models"
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	if be.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+be.APIKey)
	}
	resp, err := blockingClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var mr modelsResp
	if err := json.Unmarshal(data, &mr); err != nil {
		return nil, fmt.Errorf("%s", truncate(string(data)))
	}
	out := make([]string, 0, len(mr.Data))
	for _, m := range mr.Data {
		out = append(out, m.ID)
	}
	sort.Strings(out)
	return out, nil
}

func callBlocking(be Backend, cfg Config, messages []Message) (*Message, error) {
	req, err := buildRequest(be, cfg, messages, false)
	if err != nil {
		return nil, err
	}
	resp, err := blockingClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var cr chatResponse
	if err := json.Unmarshal(data, &cr); err != nil {
		return nil, fmt.Errorf("bad response: %s", truncate(string(data)))
	}
	if cr.Error != nil {
		return nil, fmt.Errorf("%s", cr.Error.Message)
	}
	if len(cr.Choices) == 0 {
		return nil, fmt.Errorf("empty choices: %s", truncate(string(data)))
	}
	return &cr.Choices[0].Message, nil
}

// callStreaming streams the response, invoking onReasoning for each thinking
// delta and onContent for each answer delta, and returns the fully-assembled
// assistant Message (content + tool_calls).
func callStreaming(be Backend, cfg Config, messages []Message, onReasoning, onContent func(string)) (*Message, error) {
	req, err := buildRequest(be, cfg, messages, true)
	if err != nil {
		return nil, err
	}
	resp, err := streamClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(data)))
	}
	reader := bufio.NewReader(resp.Body)
	var contentB strings.Builder
	toolAcc := map[int]*ToolCall{}
	var order []int
	for {
		line, rerr := reader.ReadString('\n')
		if s := strings.TrimRight(line, "\r\n"); strings.HasPrefix(s, "data:") {
			payload := strings.TrimSpace(s[len("data:"):])
			if payload == "[DONE]" {
				break
			}
			var chunk streamChunk
			if json.Unmarshal([]byte(payload), &chunk) == nil && len(chunk.Choices) > 0 {
				d := chunk.Choices[0].Delta
				if r := d.ReasoningContent; r != "" {
					onReasoning(r)
				} else if d.Reasoning != "" {
					onReasoning(d.Reasoning)
				}
				if d.Content != "" {
					contentB.WriteString(d.Content)
					onContent(d.Content)
				}
				for _, tc := range d.ToolCalls {
					acc, ok := toolAcc[tc.Index]
					if !ok {
						acc = &ToolCall{Type: "function"}
						toolAcc[tc.Index] = acc
						order = append(order, tc.Index)
					}
					if tc.ID != "" {
						acc.ID = tc.ID
					}
					if tc.Function.Name != "" {
						acc.Function.Name = tc.Function.Name
					}
					acc.Function.Arguments += tc.Function.Arguments
				}
			}
		}
		if rerr != nil {
			break
		}
	}
	msg := &Message{Role: "assistant", Content: contentB.String()}
	sort.Ints(order)
	for _, idx := range order {
		msg.ToolCalls = append(msg.ToolCalls, *toolAcc[idx])
	}
	return msg, nil
}

// printToolResult shows the raw tool output to the user (not just to the model),
// dimmed and indented so it reads as a transparency log under the [tool] line.
func printToolResult(result string) {
	result = strings.TrimRight(result, "\n")
	if result == "" {
		return
	}
	for _, ln := range strings.Split(result, "\n") {
		fmt.Printf("%s  │ %s%s\n", dim, ln, rst)
	}
}

// converse runs the agent loop, printing output directly (streamed or not),
// and returns the updated message slice. label is the answer prompt (the active
// backend name), so it tracks backend switches instead of always saying "ds4".
func converse(label string, be Backend, cfg Config, messages []Message) []Message {
	answer := green + label + ">" + rst
	for step := 0; step < cfg.MaxToolSteps; step++ {
		var msg *Message
		var err error
		thinkingOpen, answerOpen := false, false
		if cfg.Stream {
			onReasoning := func(s string) {
				if !cfg.ShowThinking {
					return
				}
				if !thinkingOpen {
					fmt.Printf("%s🤔 ", dim)
					thinkingOpen = true
				}
				fmt.Print(s)
			}
			onContent := func(s string) {
				if thinkingOpen {
					fmt.Print(rst + "\n")
					thinkingOpen = false
				}
				if !answerOpen {
					fmt.Print(answer + " ")
					answerOpen = true
				}
				fmt.Print(s)
			}
			msg, err = callStreaming(be, cfg, messages, onReasoning, onContent)
			if thinkingOpen {
				fmt.Print(rst + "\n")
			}
			if answerOpen {
				fmt.Println()
			}
		} else {
			msg, err = callBlocking(be, cfg, messages)
		}
		if err != nil {
			fmt.Printf("%sエラー: %s%s\n", red, err, rst)
			return messages
		}
		if !cfg.Stream && cfg.ShowThinking {
			if r := msg.ReasoningContent; r != "" {
				fmt.Printf("%s🤔 %s%s\n", dim, r, rst)
			} else if msg.Reasoning != "" {
				fmt.Printf("%s🤔 %s%s\n", dim, msg.Reasoning, rst)
			}
		}
		asst := Message{Role: "assistant", Content: msg.Content}
		if len(msg.ToolCalls) > 0 {
			asst.ToolCalls = msg.ToolCalls
		}
		messages = append(messages, asst)
		if len(msg.ToolCalls) == 0 {
			if !cfg.Stream {
				fmt.Printf("%s %s\n", answer, msg.Content)
			}
			return messages
		}
		for _, tc := range msg.ToolCalls {
			var args map[string]interface{}
			_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
			shown := tc.Function.Arguments
			if len(shown) > 100 {
				shown = shown[:100] + "…"
			}
			fmt.Printf("%s  [tool] %s %s%s\n", dim, tc.Function.Name, shown, rst)
			result := dispatch(tc.Function.Name, args)
			printToolResult(result)
			messages = append(messages, Message{Role: "tool", ToolCallID: tc.ID, Content: result})
		}
	}
	fmt.Printf("%s(stopped: reached max tool steps)%s\n", dim, rst)
	return messages
}

// ---------- CLI ----------

type override struct {
	backend, apiBase, apiKey, model string
	stream                          string // "", "on", "off"
	think                           string // "", "on", "off"
}

func parseArgs() (ov override, oneshot string, list, help bool) {
	args := os.Args[1:]
	val := func(i *int) string {
		if *i+1 < len(args) {
			*i++
			return args[*i]
		}
		return ""
	}
	i := 0
	for i < len(args) {
		a := args[i]
		switch {
		case a == "--backend" || a == "-b":
			ov.backend = val(&i)
		case strings.HasPrefix(a, "--backend="):
			ov.backend = a[len("--backend="):]
		case a == "--api-base":
			ov.apiBase = val(&i)
		case strings.HasPrefix(a, "--api-base="):
			ov.apiBase = a[len("--api-base="):]
		case a == "--api-key":
			ov.apiKey = val(&i)
		case strings.HasPrefix(a, "--api-key="):
			ov.apiKey = a[len("--api-key="):]
		case a == "--model" || a == "-m":
			ov.model = val(&i)
		case strings.HasPrefix(a, "--model="):
			ov.model = a[len("--model="):]
		case a == "--stream":
			ov.stream = "on"
		case a == "--no-stream":
			ov.stream = "off"
		case a == "--think":
			ov.think = "on"
		case a == "--no-think":
			ov.think = "off"
		case a == "--list" || a == "--list-backends":
			list = true
		case a == "--help" || a == "-h":
			help = true
		default:
			oneshot = strings.Join(args[i:], " ")
			return
		}
		i++
	}
	return
}

const usage = `poclaw — tiny agent for the Pomera DM200 (any OpenAI-compatible backend)

Usage:
  poclaw [flags] ["one-shot prompt"]
  poclaw                       interactive REPL

Flags:
  -b, --backend NAME           use a named backend from config (e.g. ds4, ollama)
      --api-base URL           override the endpoint base URL (…/v1)
      --api-key KEY            override the API key
  -m, --model NAME             override the model
      --stream / --no-stream   force streaming on/off
      --think / --no-think     show/hide model thinking (reasoning)
      --list                   list configured backends and exit
  -h, --help                   show this help

Env overrides: POCLAW_BACKEND, POCLAW_API_BASE, POCLAW_API_KEY, POCLAW_MODEL
Config: ~/.poclaw/config.json

REPL commands: /backend [name]  /models  /model NAME  /stream on|off  /think on|off  /config  /tools  /reset  /exit
`

func applyOverrides(cfg *Config, ov override) {
	if ov.stream == "on" {
		cfg.Stream = true
	} else if ov.stream == "off" {
		cfg.Stream = false
	}
	if ov.think == "on" {
		cfg.ShowThinking = true
	} else if ov.think == "off" {
		cfg.ShowThinking = false
	}
}

func listBackends(cfg Config, active string) {
	names := make([]string, 0, len(cfg.Backends))
	for k := range cfg.Backends {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, n := range names {
		mark := "  "
		if n == active {
			mark = "* "
		}
		be := cfg.Backends[n]
		fmt.Printf("%s%-10s %s  (%s)\n", mark, n, be.Model, be.APIBase)
	}
}

func main() {
	ov, oneshot, list, help := parseArgs()
	cfg := loadConfig()
	applyOverrides(&cfg, ov)
	be, active, err := resolveBackend(cfg, ov)

	if help {
		fmt.Print(usage)
		return
	}
	if list {
		listBackends(cfg, active)
		return
	}
	if err != nil {
		fmt.Printf("%sconfig error: %s%s\n", red, err, rst)
		os.Exit(1)
	}

	// one-shot mode
	if oneshot != "" {
		messages := []Message{
			{Role: "system", Content: cfg.System},
			{Role: "user", Content: oneshot},
		}
		converse(active, be, cfg, messages)
		return
	}

	// REPL
	messages := []Message{{Role: "system", Content: cfg.System}}
	streamLabel := "off"
	if cfg.Stream {
		streamLabel = "on"
	}
	fmt.Printf("%spoclaw%s (go) → [%s] %s @ %s  (stream %s)\n", bold, rst, active, be.Model, be.APIBase, streamLabel)
	fmt.Println("一行で話しかけてください（↑↓で履歴）。 /backend /models /model /stream /think /config /tools /reset /exit")
	lr := newLineReader()
	prompt := cyan + "you>" + rst + " "
	for {
		line, ok := lr.ReadLine(prompt)
		if !ok {
			break
		}
		user := strings.TrimSpace(line)
		if user == "" {
			continue
		}
		// commands
		if strings.HasPrefix(user, "/") {
			parts := strings.Fields(user)
			switch parts[0] {
			case "/exit", "/quit":
				return
			case "/reset":
				messages = []Message{{Role: "system", Content: cfg.System}}
				fmt.Println("(履歴をクリアしました)")
			case "/tools":
				for _, t := range tools {
					fmt.Printf("  - %s: %s\n", t.Function.Name, t.Function.Description)
				}
			case "/config":
				fmt.Printf("  backend=%s  model=%s  api_base=%s  stream=%v\n", active, be.Model, be.APIBase, cfg.Stream)
			case "/models":
				ms, ferr := fetchModels(be)
				if ferr != nil {
					fmt.Printf("%sモデル取得失敗: %s%s\n", red, ferr, rst)
					break
				}
				if len(ms) == 0 {
					fmt.Println("  (モデルが返りませんでした)")
					break
				}
				if pick, ok := selectFromList("models @ "+active, ms, be.Model); ok {
					be.Model = pick
					fmt.Printf("(model → %s)\n", be.Model)
				}
			case "/backend":
				if len(parts) < 2 {
					listBackends(cfg, active)
				} else if nb, ok := cfg.Backends[parts[1]]; ok {
					active, be = parts[1], nb
					fmt.Printf("(backend → %s: %s @ %s)\n", active, be.Model, be.APIBase)
				} else {
					fmt.Printf("%s不明なbackend: %s%s\n", red, parts[1], rst)
				}
			case "/model":
				if len(parts) >= 2 {
					be.Model = parts[1]
					fmt.Printf("(model → %s)\n", be.Model)
				} else {
					fmt.Printf("  model=%s\n", be.Model)
				}
			case "/stream":
				if len(parts) >= 2 {
					cfg.Stream = parts[1] == "on" || parts[1] == "true"
				}
				fmt.Printf("  stream=%v\n", cfg.Stream)
			case "/think":
				if len(parts) >= 2 {
					cfg.ShowThinking = parts[1] == "on" || parts[1] == "true"
				}
				fmt.Printf("  show_thinking=%v\n", cfg.ShowThinking)
			default:
				fmt.Printf("%s不明なコマンド: %s%s\n", red, parts[0], rst)
			}
			continue
		}
		messages = append(messages, Message{Role: "user", Content: user})
		if !cfg.Stream {
			fmt.Printf("%s  …考え中…%s\n", dim, rst)
		}
		messages = converse(active, be, cfg, messages)
	}
}
