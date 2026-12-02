package router

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pku-zhb/cua-chrome-bridge/internal/bridge"
)

const OfficialBinary = "/Applications/CuaDriver.app/Contents/MacOS/cua-driver"

var BrowserTools = map[string]bool{
	"browser_prepare":    true,
	"get_browser_state":  true,
	"browser_navigate":   true,
	"browser_click":      true,
	"browser_type":       true,
	"browser_pointer":    true,
	"browser_select":     true,
	"browser_screenshot": true,
	"browser_eval":       true,
	"browser_dialog":     true,
	"browser_download":   true,
	"browser_close_tab":  true,
	"browser_detach":     true,
	"browser_cookies":    true,
}

type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

var ExtraTools = []ToolDef{
	{
		Name:        "browser_screenshot",
		Description: "Capture a background or active Chrome tab screenshot (PNG/JPEG) via CUA Chrome Bridge without focusing the tab.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tab_id":      map[string]any{"type": "string", "description": "Tab ID from get_browser_state / browser_prepare"},
				"output_path": map[string]any{"type": "string", "description": "Optional absolute path to save the screenshot file"},
				"format":      map[string]any{"type": "string", "enum": []string{"png", "jpeg"}},
				"full_page":   map[string]any{"type": "boolean", "description": "Capture beyond viewport"},
			},
		},
	},
	{
		Name:        "browser_eval",
		Description: "Evaluate a JavaScript expression in a background or active Chrome tab via CUA Chrome Bridge.",
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"expression"},
			"properties": map[string]any{
				"tab_id":     map[string]any{"type": "string"},
				"expression": map[string]any{"type": "string"},
			},
		},
	},
	{
		Name:        "browser_close_tab",
		Description: "Close a Chrome tab via CUA Chrome Bridge.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tab_id": map[string]any{"type": "string"},
			},
		},
	},
	{
		Name:        "browser_detach",
		Description: "Immediately detach Chrome debugger from one tab or all tabs to clear the debugging banner.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tab_id": map[string]any{"type": "string"},
			},
		},
	},
	{
		Name:        "browser_cookies",
		Description: "Read cookies (including HttpOnly) for a specific URL or domain via CUA Chrome Bridge.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url":    map[string]any{"type": "string"},
				"domain": map[string]any{"type": "string"},
				"name":   map[string]any{"type": "string"},
			},
		},
	},
}

func OfficialPath() string {
	if p := os.Getenv("CUA_DRIVER_OFFICIAL_BIN"); p != "" {
		return p
	}
	return OfficialBinary
}

// ShouldRouteToPlugin returns true if a tool call should be handled by the Chrome extension bridge.
func ShouldRouteToPlugin(tool string, args map[string]any, sockPath string) bool {
	if !BrowserTools[tool] {
		return false
	}
	if os.Getenv("CUA_CHROME_BRIDGE_DISABLE") == "1" {
		return false
	}
	// If caller explicitly asks for an isolated Chrome launch, let official cua-driver handle it.
	if strat, ok := args["strategy"].(map[string]any); ok {
		if k, _ := strat["kind"].(string); strings.HasPrefix(k, "isolated") {
			return false
		}
	}
	if prof, ok := args["profile"].(map[string]any); ok {
		if m, _ := prof["mode"].(string); strings.HasPrefix(m, "isolated") {
			return false
		}
	}
	return bridge.IsReachable(sockPath)
}

// ExecutePluginTool invokes the Chrome extension bridge and handles optional screenshot file writing.
func ExecutePluginTool(ctx context.Context, sockPath, tool string, args map[string]any) (string, error) {
	resp, err := bridge.Call(ctx, sockPath, tool, args)
	if err != nil {
		return "", err
	}
	if !resp.OK {
		return "", fmt.Errorf("cua-chrome-bridge (%s): %s", tool, resp.Error)
	}
	if outPath, _ := args["output_path"].(string); outPath != "" {
		var m map[string]any
		if err := json.Unmarshal(resp.Result, &m); err == nil {
			if b64, ok := m["screenshot_b64"].(string); ok && b64 != "" {
				data, decErr := base64.StdEncoding.DecodeString(b64)
				if decErr == nil {
					_ = os.MkdirAll(filepath.Dir(outPath), 0o755)
					if wErr := os.WriteFile(outPath, data, 0o644); wErr == nil {
						delete(m, "screenshot_b64")
						m["screenshot_path"] = outPath
						m["screenshot_bytes"] = len(data)
						if b, err := json.MarshalIndent(m, "", "  "); err == nil {
							return string(b), nil
						}
					}
				}
			}
		}
	}
	var pretty any
	if err := json.Unmarshal(resp.Result, &pretty); err == nil {
		if b, err := json.MarshalIndent(pretty, "", "  "); err == nil {
			return string(b), nil
		}
	}
	return string(resp.Result), nil
}

// ExecOfficial replaces the current process with the official signed cua-driver binary.
func ExecOfficial(args []string) error {
	bin := OfficialPath()
	argv := append([]string{bin}, args...)
	return syscall.Exec(bin, argv, os.Environ())
}

// RunListTools prints official cua-driver list-tools output plus extra plugin tools.
func RunListTools() int {
	cmd := exec.Command(OfficialPath(), "list-tools")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	for _, t := range ExtraTools {
		fmt.Printf("%s: %s\n", t.Name, t.Description)
	}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		return 1
	}
	return 0
}

// RunDescribe prints schema for extra plugin tools or execs official cua-driver.
func RunDescribe(tool string) int {
	for _, t := range ExtraTools {
		if t.Name == tool {
			b, _ := json.MarshalIndent(t.InputSchema, "", "  ")
			fmt.Printf("name: %s\n\ndescription:\n%s\n\ninput_schema:\n%s\n", t.Name, t.Description, string(b))
			return 0
		}
	}
	if err := ExecOfficial([]string{"describe", tool}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// RunMCPProxy proxies MCP stdio JSON-RPC to official cua-driver mcp while routing browser tools to the extension.
func RunMCPProxy(sockPath string) int {
	cmd := exec.Command(OfficialPath(), "mcp")
	childIn, err := cmd.StdinPipe()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	childOut, err := cmd.StdoutPipe()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	var outMu sync.Mutex
	writeClient := func(b []byte) {
		outMu.Lock()
		defer outMu.Unlock()
		_, _ = os.Stdout.Write(append(b, '\n'))
	}

	var listIDs sync.Map

	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(childOut)
		sc.Buffer(make([]byte, 64*1024), bridge.MaxMessageSize)
		for sc.Scan() {
			line := sc.Bytes()
			var msg map[string]any
			if json.Unmarshal(line, &msg) == nil {
				idKey := fmt.Sprintf("%v", msg["id"])
				if _, ok := listIDs.LoadAndDelete(idKey); ok {
					if res, ok := msg["result"].(map[string]any); ok {
						if tools, ok := res["tools"].([]any); ok {
							for _, et := range ExtraTools {
								tools = append(tools, et)
							}
							res["tools"] = tools
							if patched, err := json.Marshal(msg); err == nil {
								writeClient(patched)
								continue
							}
						}
					}
				}
			}
			writeClient(line)
		}
	}()

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), bridge.MaxMessageSize)
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		var msg map[string]any
		if json.Unmarshal(line, &msg) == nil {
			method, _ := msg["method"].(string)
			if method == "tools/list" && msg["id"] != nil {
				listIDs.Store(fmt.Sprintf("%v", msg["id"]), true)
			}
			if method == "tools/call" && msg["id"] != nil {
				if params, ok := msg["params"].(map[string]any); ok {
					toolName, _ := params["name"].(string)
					toolArgs, _ := params["arguments"].(map[string]any)
					if toolArgs == nil {
						toolArgs = map[string]any{}
					}
					if ShouldRouteToPlugin(toolName, toolArgs, sockPath) {
						go func(reqID any, name string, args map[string]any) {
							ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
							defer cancel()
							text, callErr := ExecutePluginTool(ctx, sockPath, name, args)
							resp := map[string]any{
								"jsonrpc": "2.0",
								"id":      reqID,
							}
							if callErr != nil {
								resp["result"] = map[string]any{
									"isError": true,
									"content": []map[string]any{{"type": "text", "text": callErr.Error()}},
								}
							} else {
								resp["result"] = map[string]any{
									"content": []map[string]any{{"type": "text", "text": text}},
								}
							}
							if b, err := json.Marshal(resp); err == nil {
								writeClient(b)
							}
						}(msg["id"], toolName, toolArgs)
						continue
					}
				}
			}
		}
		_, _ = childIn.Write(append(line, '\n'))
	}
	_ = childIn.Close()
	<-done
	_ = cmd.Wait()
	return 0
}
