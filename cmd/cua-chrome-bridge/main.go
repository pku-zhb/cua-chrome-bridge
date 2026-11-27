package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/pku-zhb/cua-chrome-bridge/internal/bridge"
	"github.com/pku-zhb/cua-chrome-bridge/internal/router"
)

func main() {
	os.Exit(run(os.Args))
}

func run(argv []string) int {
	args := argv[1:]
	sockPath := bridge.SocketPath()

	if len(args) > 0 {
		switch args[0] {
		case "native-host":
			ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer cancel()
			host := bridge.NewNativeHost(os.Stdin, os.Stdout, sockPath)
			if err := host.Run(ctx); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			return 0

		case "plugin":
			return handlePluginSubcommand(args[1:], sockPath)

		case "call":
			if len(args) >= 2 {
				tool := args[1]
				toolArgs := map[string]any{}
				if len(args) >= 3 && args[2] != "" {
					if err := json.Unmarshal([]byte(args[2]), &toolArgs); err != nil {
						toolArgs = nil
					}
				}
				if toolArgs != nil && router.ShouldRouteToPlugin(tool, toolArgs, sockPath) {
					ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
					defer cancel()
					out, err := router.ExecutePluginTool(ctx, sockPath, tool, toolArgs)
					if err != nil {
						fmt.Fprintln(os.Stderr, err)
						return 1
					}
					fmt.Println(out)
					return 0
				}
			}

		case "list-tools":
			return router.RunListTools()

		case "describe":
			if len(args) >= 2 {
				return router.RunDescribe(args[1])
			}

		case "mcp":
			return router.RunMCPProxy(sockPath)
		}
	}

	if err := router.ExecOfficial(args); err != nil {
		fmt.Fprintf(os.Stderr, "failed to exec official cua-driver (%s): %v\n", router.OfficialPath(), err)
		return 1
	}
	return 0
}

func nativeMessagingDir(home string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "Google", "Chrome", "NativeMessagingHosts")
	}
	return filepath.Join(home, ".config", "google-chrome", "NativeMessagingHosts")
}

func handlePluginSubcommand(args []string, sockPath string) int {
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "status":
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		resp, err := bridge.Call(ctx, sockPath, "ping", nil)
		if err != nil {
			fmt.Printf("plugin: disconnected (%v)\nsocket: %s\nextension_id: %s\n", err, sockPath, bridge.ExtensionID)
			return 1
		}
		fmt.Printf("plugin: connected\nsocket: %s\nextension_id: %s\nstatus: %s\n", sockPath, bridge.ExtensionID, string(resp.Result))
		return 0

	case "install":
		home, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		binPath, err := os.Executable()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		binPath, _ = filepath.EvalSymlinks(binPath)
		wrapperDir := filepath.Join(home, ".local", "share", "cua-chrome-bridge", "bin")
		_ = os.MkdirAll(wrapperDir, 0o755)
		hostWrapper := filepath.Join(wrapperDir, "native-host.sh")
		wrapperScript := fmt.Sprintf("#!/bin/sh\nexec %q native-host\n", binPath)
		if err := os.WriteFile(hostWrapper, []byte(wrapperScript), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		nmDir := nativeMessagingDir(home)
		if err := os.MkdirAll(nmDir, 0o755); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		manifest := map[string]any{
			"name":            bridge.NativeHostName,
			"description":     "CUA Chrome Bridge Native Messaging Host",
			"path":            hostWrapper,
			"type":            "stdio",
			"allowed_origins": []string{"chrome-extension://" + bridge.ExtensionID + "/"},
		}
		raw, _ := json.MarshalIndent(manifest, "", "  ")
		manifestPath := filepath.Join(nmDir, bridge.NativeHostName+".json")
		if err := os.WriteFile(manifestPath, append(raw, '\n'), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Printf("Installed NativeMessagingHost: %s\nHost wrapper: %s\nExtension ID: %s\n", manifestPath, hostWrapper, bridge.ExtensionID)
		return 0

	default:
		fmt.Fprintf(os.Stderr, "Usage: cua-driver plugin [status|install]\n")
		return 2
	}
}
