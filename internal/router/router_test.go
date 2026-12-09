package router

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pku-zhb/cua-chrome-bridge/internal/bridge"
)

type failingReader struct {
	called bool
}

func (f *failingReader) Read(p []byte) (int, error) {
	f.called = true
	return 0, io.EOF
}

func TestParseCLIToolCall(t *testing.T) {
	// 1. Direct shorthand browser tool call (no `call` subcommand)
	got, ok, err := ParseCLIToolCall(
		[]string{"get_browser_state", `{"pid":15743,"window_id":113205,"session":"bella"}`},
		nil,
		false,
	)
	if err != nil || !ok {
		t.Fatalf("expected direct get_browser_state to match, ok=%v err=%v", ok, err)
	}
	if got.Tool != "get_browser_state" || got.Args["session"] != "bella" {
		t.Fatalf("unexpected parsed call: %+v", got)
	}

	// 2. Explicit `call` subcommand with --screenshot-out-file
	got, ok, err = ParseCLIToolCall(
		[]string{"call", "--text", "get_browser_state", `{"tab_id":"tab_7"}`, "--screenshot-out-file", "/tmp/snap.png"},
		nil,
		false,
	)
	if err != nil || !ok {
		t.Fatalf("expected call subcommand to match, ok=%v err=%v", ok, err)
	}
	if got.Args["output_path"] != "/tmp/snap.png" || got.Args["include_screenshot"] != true || !got.TextMode {
		t.Fatalf("unexpected screenshot options: %+v", got)
	}

	// 3. Non-browser tool must NOT match AND must NOT consume stdin!
	fr := &failingReader{}
	_, ok, err = ParseCLIToolCall([]string{"call", "click"}, fr, true)
	if err != nil || ok {
		t.Fatalf("expected non-browser tool click to pass through, ok=%v err=%v", ok, err)
	}
	if fr.called {
		t.Fatalf("expected stdin NOT to be read for non-browser tool")
	}

	// 4. Piped stdin JSON for browser tool
	got, ok, err = ParseCLIToolCall(
		[]string{"browser_navigate"},
		strings.NewReader(`{"url":"https://example.com","new_tab":true}`),
		true,
	)
	if err != nil || !ok {
		t.Fatalf("expected piped browser_navigate to match, ok=%v err=%v", ok, err)
	}
	if got.Args["url"] != "https://example.com" || string(got.RawStdin) == "" {
		t.Fatalf("unexpected piped args: %+v", got)
	}

	// 5. --help and --socket must pass through to official binary
	if _, ok, err = ParseCLIToolCall([]string{"browser_click", "--help"}, nil, false); ok || err != nil {
		t.Fatalf("expected --help to pass through")
	}
	if _, ok, err = ParseCLIToolCall([]string{"--socket", "/tmp/x.sock", "get_browser_state"}, nil, false); ok || err != nil {
		t.Fatalf("expected --socket to pass through")
	}
}

func startMockBridge(t *testing.T, handler func(req bridge.Request) (bool, any, string)) (string, func()) {
	t.Helper()
	extToHostR, extToHostW := io.Pipe()
	hostToExtR, hostToExtW := io.Pipe()
	dir, err := os.MkdirTemp("/tmp", "ccb-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "bridge.sock")

	ctx, cancel := context.WithCancel(context.Background())
	host := bridge.NewNativeHost(extToHostR, hostToExtW, sock)
	done := make(chan error, 1)
	go func() { done <- host.Run(ctx) }()

	go func() {
		for {
			raw, err := bridge.ReadNativeMessage(hostToExtR)
			if err != nil {
				return
			}
			var req bridge.Request
			_ = json.Unmarshal(raw, &req)
			var resp bridge.Response
			resp.ID = req.ID
			if req.Tool == "ping" {
				resp.OK = true
				resp.Result = json.RawMessage(`{"ok":true}`)
			} else {
				okVal, res, errMsg := handler(req)
				resp.OK = okVal
				resp.Error = errMsg
				if res != nil {
					b, _ := json.Marshal(res)
					resp.Result = b
				}
			}
			b, _ := json.Marshal(resp)
			_ = bridge.WriteNativeMessage(extToHostW, b)
		}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if bridge.IsReachable(sock) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	cleanup := func() {
		_ = extToHostW.Close()
		_ = hostToExtW.Close()
		cancel()
		<-done
	}
	return sock, cleanup
}

func TestExecutePluginToolCompatibilityAndRunSteps(t *testing.T) {
	var mu sync.Mutex
	var recorded []bridge.Request

	sock, cleanup := startMockBridge(t, func(req bridge.Request) (bool, any, string) {
		mu.Lock()
		recorded = append(recorded, req)
		mu.Unlock()

		switch req.Tool {
		case "get_browser_state":
			if req.Args["tab_id"] == nil {
				return true, map[string]any{
					"ok":        true,
					"mode":      "plugin_extension",
					"target_id": "ext_chrome_default",
					"tabs":      []any{map[string]any{"tab_id": "tab_42", "url": "https://marquee.gs.com/"}},
				}, ""
			}
			return true, map[string]any{
				"ok":          true,
				"mode":        "plugin_extension",
				"target_id":   "ext_chrome_default",
				"tab_id":      req.Args["tab_id"],
				"snapshot_id": "p1",
				"elements": []any{
					map[string]any{"ref": "p1:1", "tag": "button", "role": "button", "name": "Cancel"},
					map[string]any{"ref": "p1:2", "tag": "input", "role": "textbox", "name": "Enter criteria"},
				},
				"text": "Header\nEnter criteria below\nFooter",
			}, ""
		case "browser_type":
			return true, map[string]any{
				"ok":           true,
				"tab_id":       req.Args["tab_id"],
				"typed_length": 5,
			}, ""
		case "browser_detach":
			return true, map[string]any{"ok": true}, ""
		default:
			return false, nil, "unexpected tool " + req.Tool
		}
	})
	defer cleanup()

	ctx := context.Background()

	// 1. Bind call adds status=ok, binding_quality=exact, mutation_allowed=true
	out, err := ExecutePluginTool(ctx, sock, "get_browser_state", map[string]any{"pid": 15743, "window_id": 113205, "session": "bella"})
	if err != nil {
		t.Fatalf("bind get_browser_state failed: %v", err)
	}
	var bindRes map[string]any
	_ = json.Unmarshal([]byte(out), &bindRes)
	if bindRes["status"] != "ok" || bindRes["binding_quality"] != "exact" || bindRes["mutation_allowed"] != true {
		t.Fatalf("missing bind fields: %+v", bindRes)
	}

	// 2. Query filter + max_nodes + tab-42 normalization
	out, err = ExecutePluginTool(ctx, sock, "get_browser_state", map[string]any{
		"tab_id":    "tab-42",
		"query":     "criteria",
		"max_nodes": 50,
	})
	if err != nil {
		t.Fatalf("query get_browser_state failed: %v", err)
	}
	var snapRes map[string]any
	_ = json.Unmarshal([]byte(out), &snapRes)
	els, _ := snapRes["elements"].([]any)
	if len(els) != 1 || snapRes["matched_elements"] != float64(1) {
		t.Fatalf("expected 1 filtered element, got: %+v", snapRes)
	}

	// 3. run_steps with browser_type(replace:true) + observe:{}
	stepsArgs := map[string]any{
		"steps": []any{
			map[string]any{
				"tool": "browser_type",
				"args": map[string]any{
					"tab_id":  "tab-42",
					"ref":     "p1:2",
					"text":    "KOREA",
					"replace": true,
					"session": "bella",
				},
			},
		},
		"observe": map[string]any{"query": "criteria"},
	}
	if !ShouldRouteToPlugin("run_steps", stepsArgs, sock) {
		t.Fatalf("expected browser-only run_steps to route to plugin")
	}
	out, err = ExecutePluginTool(ctx, sock, "run_steps", stepsArgs)
	if err != nil {
		t.Fatalf("run_steps failed: %v", err)
	}
	var stepsRes map[string]any
	_ = json.Unmarshal([]byte(out), &stepsRes)
	if stepsRes["completed_steps"] != float64(1) || stepsRes["observation"] == nil {
		t.Fatalf("unexpected run_steps result: %+v", stepsRes)
	}

	// Verify mixed native + browser run_steps does NOT route to plugin
	mixedArgs := map[string]any{
		"steps": []any{
			map[string]any{"tool": "click", "args": map[string]any{"pid": 1}},
		},
	}
	if ShouldRouteToPlugin("run_steps", mixedArgs, sock) {
		t.Fatalf("expected native GUI run_steps NOT to route to plugin")
	}

	// 4. TryPluginEndSession sends browser_detach with session
	TryPluginEndSession(sock, map[string]any{"session": "bella"})

	mu.Lock()
	defer mu.Unlock()
	foundClear := false
	foundDetach := false
	for _, r := range recorded {
		if r.Tool == "browser_type" && r.Args["clear"] == true && r.Args["tab_id"] == "tab_42" {
			foundClear = true
		}
		if r.Tool == "browser_detach" && r.Args["session"] == "bella" {
			foundDetach = true
		}
	}
	if !foundClear {
		t.Fatalf("expected browser_type replace:true to map to clear:true and tab_42")
	}
	if !foundDetach {
		t.Fatalf("expected TryPluginEndSession to send browser_detach for session bella")
	}
}
