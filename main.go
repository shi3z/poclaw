// poclaw — a tiny single-binary agent for the Pomera DM200, inspired by sipeed/picoclaw.
// Talks to a DS4 (DwarfStar4 / DeepSeek V4 Flash) OpenAI-compatible server.
// Pure Go standard library, no external deps. Cross-compiled for linux/arm (GOARM=7).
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
	"strings"
	"time"
)

// ---------- config ----------

type Config struct {
	APIBase      string  `json:"api_base"`
	APIKey       string  `json:"api_key"`
	Model        string  `json:"model"`
	MaxTokens    int     `json:"max_tokens"`
	Temperature  float64 `json:"temperature"`
	MaxToolSteps int     `json:"max_tool_steps"`
	System       string  `json:"system"`
}

func defaultConfig() Config {
	return Config{
		APIBase:      "http://100.75.236.123:8090/v1",
		APIKey:       "dsv4-local",
		Model:        "deepseek-v4-flash",
		MaxTokens:    2048,
		Temperature:  0.3,
		MaxToolSteps: 8,
		System: "You are poclaw, a tiny helpful agent running ON a Pomera DM200 " +
			"(Debian 11, ARMv7, 1GB RAM). You can run shell commands and read/write " +
			"files through the provided tools to inspect and operate this machine. " +
			"Prefer one focused tool call at a time. Keep answers concise. " +
			"When the user writes Japanese, answer in Japanese.",
	}
}

func configPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".poclaw", "config.json")
}

func loadConfig() Config {
	cfg := defaultConfig()
	p := configPath()
	if b, err := os.ReadFile(p); err == nil {
		// overlay user values on defaults
		_ = json.Unmarshal(b, &cfg)
		return cfg
	}
	// write defaults on first run
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if b, err := json.MarshalIndent(cfg, "", "  "); err == nil {
		_ = os.WriteFile(p, b, 0o644)
	}
	return cfg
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
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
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

var httpClient = &http.Client{Timeout: 300 * time.Second}

func callLLM(cfg Config, messages []Message) (*Message, error) {
	reqBody := chatRequest{
		Model:       cfg.Model,
		Messages:    messages,
		Tools:       tools,
		ToolChoice:  "auto",
		MaxTokens:   cfg.MaxTokens,
		Temperature: cfg.Temperature,
		Stream:      false,
	}
	b, _ := json.Marshal(reqBody)
	url := strings.TrimRight(cfg.APIBase, "/") + "/chat/completions"
	req, err := http.NewRequest("POST", url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	resp, err := httpClient.Do(req)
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

func runAgent(cfg Config, messages []Message) (string, []Message) {
	for step := 0; step < cfg.MaxToolSteps; step++ {
		msg, err := callLLM(cfg, messages)
		if err != nil {
			return red + "エラー: " + err.Error() + rst, messages
		}
		asst := Message{Role: "assistant", Content: msg.Content}
		if len(msg.ToolCalls) > 0 {
			asst.ToolCalls = msg.ToolCalls
		}
		messages = append(messages, asst)
		if len(msg.ToolCalls) == 0 {
			return asst.Content, messages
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
			messages = append(messages, Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    result,
			})
		}
	}
	return "(stopped: reached max tool steps)", messages
}

// ---------- main ----------

func main() {
	cfg := loadConfig()

	// one-shot mode
	if len(os.Args) > 1 {
		messages := []Message{
			{Role: "system", Content: cfg.System},
			{Role: "user", Content: strings.Join(os.Args[1:], " ")},
		}
		reply, _ := runAgent(cfg, messages)
		fmt.Println(reply)
		return
	}

	// REPL
	messages := []Message{{Role: "system", Content: cfg.System}}
	fmt.Printf("%spoclaw%s (go) → %s @ %s\n", bold, rst, cfg.Model, cfg.APIBase)
	fmt.Println("一行で話しかけてください。 /tools 一覧  /reset 履歴クリア  /exit 終了")
	in := bufio.NewReader(os.Stdin)
	for {
		fmt.Printf("%syou>%s ", cyan, rst)
		line, err := in.ReadString('\n')
		if err != nil { // EOF / Ctrl-D
			fmt.Println()
			break
		}
		user := strings.TrimSpace(line)
		if user == "" {
			continue
		}
		switch user {
		case "/exit", "/quit":
			return
		case "/reset":
			messages = []Message{{Role: "system", Content: cfg.System}}
			fmt.Println("(履歴をクリアしました)")
			continue
		case "/tools":
			for _, t := range tools {
				fmt.Printf("  - %s: %s\n", t.Function.Name, t.Function.Description)
			}
			continue
		}
		messages = append(messages, Message{Role: "user", Content: user})
		fmt.Printf("%s  …考え中…%s\n", dim, rst)
		var reply string
		reply, messages = runAgent(cfg, messages)
		fmt.Printf("%sds4>%s %s\n", green, rst, reply)
	}
}
