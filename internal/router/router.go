package router

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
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
		Description: "Immediately detach Chrome debugger from one tab or all tabs and ungroup the caller session Tab Group.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tab_id":  map[string]any{"type": "string"},
				"session": map[string]any{"type": "string", "description": "Optional session label whose Chrome Tab Group should be ungrouped"},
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

var PluginToolOverrides = map[string]ToolDef{
	"browser_navigate": {
		Name:        "browser_navigate",
		Description: "Navigate an existing Chrome tab or open a new background tab (new_tab:true or omit tab_id) via CUA Chrome Bridge without stealing focus. New tabs are automatically placed in the caller session colored Chrome Tab Group.",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": true,
			"required":             []string{"url"},
			"properties": map[string]any{
				"url":        map[string]any{"type": "string", "description": "Destination URL (http:, https:, or about:)."},
				"tab_id":     map[string]any{"type": "string", "description": "Tab ID from get_browser_state. Omit or pass new_tab:true to open a new background tab."},
				"new_tab":    map[string]any{"type": "boolean", "description": "Open url in a new background tab grouped under session."},
				"target_id":  map[string]any{"type": "string", "description": "Optional target_id from get_browser_state."},
				"session":    map[string]any{"type": "string", "description": "Short session label (e.g. agent name) used for colored Chrome Tab Group isolation."},
				"timeout_ms": map[string]any{"type": "integer", "description": "Optional page-load timeout in milliseconds (default 15000)."},
			},
		},
	},
	"get_browser_state": {
		Name:        "get_browser_state",
		Description: "List all open Chrome tabs (when tab_id is omitted; no pid/window_id or browser_prepare needed) or take a semantic DOM snapshot of one tab (when tab_id is provided) via CUA Chrome Bridge in the background.",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": true,
			"properties": map[string]any{
				"tab_id":             map[string]any{"type": "string", "description": "Omit to list all open Chrome tabs; set to a tab_id (e.g. tab_123) to snapshot that tab."},
				"target_id":          map[string]any{"type": "string", "description": "Optional target_id from get_browser_state."},
				"session":            map[string]any{"type": "string", "description": "Short session label repeated across related browser calls."},
				"query":              map[string]any{"type": "string", "description": "Optional case-insensitive filter over interactive elements and page text."},
				"max_nodes":          map[string]any{"type": "integer", "description": "Maximum interactive elements to return (default 200)."},
				"include_screenshot": map[string]any{"type": "boolean", "description": "Include tab viewport screenshot."},
				"output_path":        map[string]any{"type": "string", "description": "Optional file path to save screenshot directly."},
			},
		},
	},
}

type CLIToolCall struct {
	Tool              string
	Args              map[string]any
	ScreenshotOutFile string
	TextMode          bool
	RawStdin          []byte
}

var hyphenNumericTabRe = regexp.MustCompile(`^tab-(\d+)$`)

func OfficialPath() string {
	if p := os.Getenv("CUA_DRIVER_OFFICIAL_BIN"); p != "" {
		return p
	}
	return OfficialBinary
}

func IsInterceptableTool(tool string) bool {
	return BrowserTools[tool] || tool == "run_steps" || tool == "end_session"
}

// ParseCLIToolCall recognizes both `cua-driver call [opts] <tool> [<json>]`
// and the direct shorthand `cua-driver [opts] <tool> [<json>]` taught by cua-driver 0.63+.
// It checks IsInterceptableTool before reading stdin so non-browser tools pass through untouched.
func ParseCLIToolCall(args []string, stdin io.Reader, stdinIsPipe bool) (CLIToolCall, bool, error) {
	if len(args) == 0 {
		return CLIToolCall{}, false, nil
	}
	for _, a := range args {
		if a == "--help" || a == "-h" || a == "--version" || a == "-V" {
			return CLIToolCall{}, false, nil
		}
	}

	rest := args
	if rest[0] == "call" {
		rest = rest[1:]
	}

	var parsed CLIToolCall
	var positionals []string
	var explicitSocket string

	for i := 0; i < len(rest); i++ {
		a := rest[i]
		switch {
		case a == "--text" || a == "--json":
			if a == "--text" {
				parsed.TextMode = true
			}
		case a == "--screenshot-out-file":
			if i+1 >= len(rest) {
				return CLIToolCall{}, false, nil
			}
			i++
			parsed.ScreenshotOutFile = rest[i]
		case strings.HasPrefix(a, "--screenshot-out-file="):
			parsed.ScreenshotOutFile = strings.TrimPrefix(a, "--screenshot-out-file=")
		case a == "--socket":
			if i+1 >= len(rest) {
				return CLIToolCall{}, false, nil
			}
			i++
			explicitSocket = rest[i]
		case strings.HasPrefix(a, "--socket="):
			explicitSocket = strings.TrimPrefix(a, "--socket=")
		case strings.HasPrefix(a, "-"):
			return CLIToolCall{}, false, nil
		default:
			positionals = append(positionals, a)
		}
	}

	if explicitSocket != "" || len(positionals) == 0 || len(positionals) > 2 {
		return CLIToolCall{}, false, nil
	}

	tool := positionals[0]
	if !IsInterceptableTool(tool) {
		return CLIToolCall{}, false, nil
	}

	parsed.Tool = tool
	parsed.Args = map[string]any{}

	if len(positionals) == 2 {
		raw := strings.TrimSpace(positionals[1])
		if raw != "" {
			if err := json.Unmarshal([]byte(raw), &parsed.Args); err != nil || parsed.Args == nil {
				if err == nil {
					err = fmt.Errorf("JSON arguments must be an object")
				}
				return CLIToolCall{}, false, fmt.Errorf("invalid JSON arguments for %s: %w", tool, err)
			}
		}
	} else if stdinIsPipe && stdin != nil {
		b, err := io.ReadAll(stdin)
		if err != nil {
			return CLIToolCall{}, false, fmt.Errorf("failed reading stdin for %s: %w", tool, err)
		}
		parsed.RawStdin = b
		trimmed := strings.TrimSpace(string(b))
		if trimmed != "" {
			if err := json.Unmarshal([]byte(trimmed), &parsed.Args); err != nil || parsed.Args == nil {
				if err == nil {
					err = fmt.Errorf("JSON arguments must be an object")
				}
				return CLIToolCall{}, false, fmt.Errorf("invalid stdin JSON arguments for %s: %w", tool, err)
			}
		}
	}

	if parsed.ScreenshotOutFile != "" {
		parsed.Args["output_path"] = parsed.ScreenshotOutFile
		if tool == "get_browser_state" {
			if _, exists := parsed.Args["include_screenshot"]; !exists {
				parsed.Args["include_screenshot"] = true
			}
		}
	}

	return parsed, true, nil
}

func isIsolatedBrowserArgs(args map[string]any) bool {
	if strat, ok := args["strategy"].(map[string]any); ok {
		if k, _ := strat["kind"].(string); strings.HasPrefix(k, "isolated") {
			return true
		}
	}
	if prof, ok := args["profile"].(map[string]any); ok {
		if m, _ := prof["mode"].(string); strings.HasPrefix(m, "isolated") {
			return true
		}
	}
	return false
}

func allStepsArePluginBrowserTools(args map[string]any) bool {
	stepsRaw, ok := args["steps"].([]any)
	if !ok || len(stepsRaw) == 0 {
		return false
	}
	for _, s := range stepsRaw {
		stepMap, ok := s.(map[string]any)
		if !ok {
			return false
		}
		stepTool, _ := stepMap["tool"].(string)
		if stepTool == "" {
			stepTool, _ = stepMap["name"].(string)
		}
		if !BrowserTools[stepTool] {
			return false
		}
		stepArgs, _ := stepMap["args"].(map[string]any)
		if stepArgs == nil {
			stepArgs, _ = stepMap["arguments"].(map[string]any)
		}
		if isIsolatedBrowserArgs(stepArgs) {
			return false
		}
	}
	return true
}

// ShouldRouteToPlugin returns true if a tool call should be handled by the Chrome extension bridge.
func ShouldRouteToPlugin(tool string, args map[string]any, sockPath string) bool {
	if os.Getenv("CUA_CHROME_BRIDGE_DISABLE") == "1" {
		return false
	}
	if tool == "run_steps" {
		if !allStepsArePluginBrowserTools(args) {
			return false
		}
		return bridge.IsReachable(sockPath)
	}
	if !BrowserTools[tool] {
		return false
	}
	if isIsolatedBrowserArgs(args) {
		return false
	}
	return bridge.IsReachable(sockPath)
}

// TryPluginEndSession best-effort detaches and ungroups a named session in the Chrome extension.
func TryPluginEndSession(sockPath string, args map[string]any) {
	if os.Getenv("CUA_CHROME_BRIDGE_DISABLE") == "1" {
		return
	}
	sess, _ := args["session"].(string)
	sess = strings.TrimSpace(sess)
	if sess == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	_, _ = bridge.Call(ctx, sockPath, "browser_detach", map[string]any{"session": sess})
}

func intFromAny(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case string:
		if parsed, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
			return parsed, true
		}
	}
	return 0, false
}

func normalizePluginArgs(tool string, args map[string]any) (map[string]any, string, int) {
	norm := make(map[string]any, len(args)+2)
	for k, v := range args {
		norm[k] = v
	}

	if tid, ok := norm["tab_id"].(string); ok {
		if m := hyphenNumericTabRe.FindStringSubmatch(strings.TrimSpace(tid)); len(m) == 2 {
			norm["tab_id"] = "tab_" + m[1]
		}
	}

	if tool == "browser_type" {
		if replace, ok := norm["replace"].(bool); ok && replace {
			norm["clear"] = true
		}
	}

	var queryFilter string
	requestedMax := 200
	if tool == "get_browser_state" {
		if maxNodes, ok := intFromAny(norm["max_nodes"]); ok && maxNodes > 0 {
			requestedMax = maxNodes
			if _, hasMaxEl := norm["max_elements"]; !hasMaxEl {
				norm["max_elements"] = maxNodes
			}
		} else if maxEl, ok := intFromAny(norm["max_elements"]); ok && maxEl > 0 {
			requestedMax = maxEl
		}

		if q, ok := norm["query"].(string); ok {
			queryFilter = strings.TrimSpace(q)
			if queryFilter != "" {
				scanLimit := requestedMax
				if scanLimit < 800 {
					scanLimit = 800
				}
				norm["max_elements"] = scanLimit
				if _, hasTextLim := norm["max_text_chars"]; !hasTextLim {
					norm["max_text_chars"] = 30000
				}
			}
		}
	}

	return norm, queryFilter, requestedMax
}

func filterSnapshotByQuery(m map[string]any, query string, maxOut int) {
	qLower := strings.ToLower(query)
	if els, ok := m["elements"].([]any); ok {
		total := len(els)
		matched := make([]any, 0, 16)
		for _, item := range els {
			em, ok := item.(map[string]any)
			if !ok {
				continue
			}
			hit := false
			for _, field := range []string{"name", "value", "href", "role", "tag", "ref"} {
				if s, ok := em[field].(string); ok && strings.Contains(strings.ToLower(s), qLower) {
					hit = true
					break
				}
			}
			if hit {
				matched = append(matched, em)
				if maxOut > 0 && len(matched) >= maxOut {
					break
				}
			}
		}
		m["elements"] = matched
		m["query"] = query
		m["matched_elements"] = len(matched)
		m["scanned_elements"] = total
	}

	if txt, ok := m["text"].(string); ok && txt != "" {
		lines := strings.Split(txt, "\n")
		keep := make([]bool, len(lines))
		anyHit := false
		for i, line := range lines {
			if strings.Contains(strings.ToLower(line), qLower) {
				anyHit = true
				start := i - 2
				if start < 0 {
					start = 0
				}
				end := i + 2
				if end >= len(lines) {
					end = len(lines) - 1
				}
				for j := start; j <= end; j++ {
					keep[j] = true
				}
			}
		}
		if anyHit {
			var sb strings.Builder
			for i, line := range lines {
				if keep[i] {
					if sb.Len() > 0 {
						sb.WriteByte('\n')
					}
					sb.WriteString(line)
					if sb.Len() >= 4000 {
						break
					}
				}
			}
			m["text"] = sb.String()
		} else if len(txt) > 2000 {
			m["text"] = txt[:2000]
		}
	}
}

func executeSinglePluginToolMap(ctx context.Context, sockPath, tool string, args map[string]any) (map[string]any, json.RawMessage, error) {
	normArgs, queryFilter, requestedMax := normalizePluginArgs(tool, args)
	resp, err := bridge.Call(ctx, sockPath, tool, normArgs)
	if err != nil {
		return nil, nil, err
	}
	if !resp.OK {
		return nil, nil, fmt.Errorf("cua-chrome-bridge (%s): %s", tool, resp.Error)
	}

	var m map[string]any
	if err := json.Unmarshal(resp.Result, &m); err != nil || m == nil {
		return nil, resp.Result, nil
	}

	if okVal, _ := m["ok"].(bool); okVal {
		if _, exists := m["status"]; !exists {
			m["status"] = "ok"
		}
		if tool == "get_browser_state" || tool == "browser_prepare" {
			if _, exists := m["binding_quality"]; !exists {
				m["binding_quality"] = "exact"
			}
			if _, exists := m["mutation_allowed"]; !exists {
				m["mutation_allowed"] = true
			}
		}
	}

	if tool == "get_browser_state" && queryFilter != "" {
		filterSnapshotByQuery(m, queryFilter, requestedMax)
	}

	if outPath, _ := normArgs["output_path"].(string); outPath != "" {
		if b64, ok := m["screenshot_b64"].(string); ok && b64 != "" {
			data, decErr := base64.StdEncoding.DecodeString(b64)
			if decErr == nil {
				_ = os.MkdirAll(filepath.Dir(outPath), 0o755)
				if wErr := os.WriteFile(outPath, data, 0o644); wErr == nil {
					delete(m, "screenshot_b64")
					m["screenshot_path"] = outPath
					m["screenshot_bytes"] = len(data)
				}
			}
		}
	}

	return m, resp.Result, nil
}

func extractTabIDFromResult(m map[string]any) string {
	if m == nil {
		return ""
	}
	if tid, _ := m["tab_id"].(string); tid != "" {
		return tid
	}
	if tabMap, ok := m["tab"].(map[string]any); ok {
		if tid, _ := tabMap["tab_id"].(string); tid != "" {
			return tid
		}
	}
	if createdMap, ok := m["created_tab"].(map[string]any); ok {
		if tid, _ := createdMap["tab_id"].(string); tid != "" {
			return tid
		}
	}
	return ""
}

// ExecutePluginTool invokes the Chrome extension bridge (including pure-browser run_steps batches).
func ExecutePluginTool(ctx context.Context, sockPath, tool string, args map[string]any) (string, error) {
	if tool == "run_steps" {
		stepsRaw, _ := args["steps"].([]any)
		stepResults := make([]any, 0, len(stepsRaw))
		var lastTabID, lastSession string
		if s, _ := args["session"].(string); s != "" {
			lastSession = s
		}

		for idx, rawStep := range stepsRaw {
			stepMap, _ := rawStep.(map[string]any)
			stepTool, _ := stepMap["tool"].(string)
			if stepTool == "" {
				stepTool, _ = stepMap["name"].(string)
			}
			stepArgs, _ := stepMap["args"].(map[string]any)
			if stepArgs == nil {
				stepArgs, _ = stepMap["arguments"].(map[string]any)
			}
			if stepArgs == nil {
				stepArgs = map[string]any{}
			}
			if s, _ := stepArgs["session"].(string); s != "" {
				lastSession = s
			} else if lastSession != "" {
				copied := make(map[string]any, len(stepArgs)+1)
				for k, v := range stepArgs {
					copied[k] = v
				}
				copied["session"] = lastSession
				stepArgs = copied
			}
			if tid, _ := stepArgs["tab_id"].(string); tid != "" {
				lastTabID = tid
			}

			resMap, rawRes, err := executeSinglePluginToolMap(ctx, sockPath, stepTool, stepArgs)
			if err != nil {
				return "", fmt.Errorf("run_steps failed at step %d (%s): %w", idx, stepTool, err)
			}
			if gotTab := extractTabIDFromResult(resMap); gotTab != "" {
				lastTabID = gotTab
			}
			if resMap != nil {
				stepResults = append(stepResults, map[string]any{
					"step":   idx,
					"tool":   stepTool,
					"result": resMap,
				})
			} else {
				stepResults = append(stepResults, map[string]any{
					"step":   idx,
					"tool":   stepTool,
					"result": json.RawMessage(rawRes),
				})
			}
		}

		out := map[string]any{
			"ok":              true,
			"status":          "ok",
			"mode":            "plugin_extension",
			"completed_steps": len(stepResults),
			"step_results":    stepResults,
		}

		if obsRaw, hasObs := args["observe"]; hasObs && obsRaw != nil {
			obsArgs := map[string]any{}
			if obsMap, ok := obsRaw.(map[string]any); ok {
				for k, v := range obsMap {
					obsArgs[k] = v
				}
			}
			if _, hasTab := obsArgs["tab_id"]; !hasTab && lastTabID != "" {
				obsArgs["tab_id"] = lastTabID
			}
			if _, hasSess := obsArgs["session"]; !hasSess && lastSession != "" {
				obsArgs["session"] = lastSession
			}
			obsRes, _, obsErr := executeSinglePluginToolMap(ctx, sockPath, "get_browser_state", obsArgs)
			if obsErr != nil {
				out["observation_error"] = obsErr.Error()
			} else if obsRes != nil {
				out["observation"] = obsRes
			}
		}

		b, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return "", err
		}
		return string(b), nil
	}

	m, rawRes, err := executeSinglePluginToolMap(ctx, sockPath, tool, args)
	if err != nil {
		return "", err
	}
	if m != nil {
		if b, err := json.MarshalIndent(m, "", "  "); err == nil {
			return string(b), nil
		}
	}
	var pretty any
	if err := json.Unmarshal(rawRes, &pretty); err == nil {
		if b, err := json.MarshalIndent(pretty, "", "  "); err == nil {
			return string(b), nil
		}
	}
	return string(rawRes), nil
}

// ExecOfficial replaces the current process with the official signed cua-driver binary.
func ExecOfficial(args []string) error {
	bin := OfficialPath()
	argv := append([]string{bin}, args...)
	return syscall.Exec(bin, argv, os.Environ())
}

// ExecOfficialWithStdin preserves buffered stdin when falling back after reading piped JSON.
func ExecOfficialWithStdin(args []string, rawStdin []byte) error {
	if len(rawStdin) == 0 {
		return ExecOfficial(args)
	}
	cmd := exec.Command(OfficialPath(), args...)
	cmd.Stdin = bytes.NewReader(rawStdin)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			os.Exit(ee.ExitCode())
		}
		return err
	}
	return nil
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

// RunDescribe prints schema for extra or plugin-overridden tools, or execs official cua-driver.
func RunDescribe(tool, sockPath string) int {
	for _, t := range ExtraTools {
		if t.Name == tool {
			b, _ := json.MarshalIndent(t.InputSchema, "", "  ")
			fmt.Printf("name: %s\n\ndescription:\n%s\n\ninput_schema:\n%s\n", t.Name, t.Description, string(b))
			return 0
		}
	}
	if ov, ok := PluginToolOverrides[tool]; ok && os.Getenv("CUA_CHROME_BRIDGE_DISABLE") != "1" && bridge.IsReachable(sockPath) {
		b, _ := json.MarshalIndent(ov.InputSchema, "", "  ")
		fmt.Printf("name: %s\n\ndescription:\n%s\n\ninput_schema:\n%s\n", ov.Name, ov.Description, string(b))
		return 0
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
							pluginLive := os.Getenv("CUA_CHROME_BRIDGE_DISABLE") != "1" && bridge.IsReachable(sockPath)
							if pluginLive {
								for i, item := range tools {
									if tm, ok := item.(map[string]any); ok {
										name, _ := tm["name"].(string)
										if ov, hasOv := PluginToolOverrides[name]; hasOv {
											tools[i] = ov
										}
									}
								}
							}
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
					if toolName == "end_session" {
						TryPluginEndSession(sockPath, toolArgs)
					} else if ShouldRouteToPlugin(toolName, toolArgs, sockPath) {
						go func(reqID any, name string, args map[string]any) {
							ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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
