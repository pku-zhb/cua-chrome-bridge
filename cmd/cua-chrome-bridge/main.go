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

func isStdinPipe(f *os.File) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) == 0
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

		case "list-tools":
			return router.RunListTools()

		case "describe":
			if len(args) >= 2 {
				return router.RunDescribe(args[1], sockPath)
			}

		case "mcp":
			return router.RunMCPProxy(sockPath)
		}

		parsed, matched, parseErr := router.ParseCLIToolCall(args, os.Stdin, isStdinPipe(os.Stdin))
		if parseErr != nil {
			fmt.Fprintln(os.Stderr, parseErr)
			return 2
		}
		if matched {
			if parsed.Tool == "end_session" {
				router.TryPluginEndSession(sockPath, parsed.Args)
				if err := router.ExecOfficialWithStdin(args, parsed.RawStdin); err != nil {
					fmt.Fprintf(os.Stderr, "failed to exec official cua-driver (%s): %v\n", router.OfficialPath(), err)
					return 1
				}
				return 0
			}
			if router.ShouldRouteToPlugin(parsed.Tool, parsed.Args, sockPath) {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				out, err := router.ExecutePluginTool(ctx, sockPath, parsed.Tool, parsed.Args)
				if err != nil {
					fmt.Fprintln(os.Stderr, err)
					return 1
				}
				fmt.Println(out)
				return 0
			}
			if err := router.ExecOfficialWithStdin(args, parsed.RawStdin); err != nil {
				fmt.Fprintf(os.Stderr, "failed to exec official cua-driver (%s): %v\n", router.OfficialPath(), err)
				return 1
			}
			return 0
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
