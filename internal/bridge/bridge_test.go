package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"testing"
	"time"
)

func TestNativeMessageFraming(t *testing.T) {
	var buf bytes.Buffer
	want := []byte(`{"id":"1","tool":"ping"}`)
	if err := WriteNativeMessage(&buf, want); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := ReadNativeMessage(&buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestNativeHostRoundTrip(t *testing.T) {
	extToHostR, extToHostW := io.Pipe()
	hostToExtR, hostToExtW := io.Pipe()
	sock := filepath.Join(t.TempDir(), "bridge.sock")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	host := NewNativeHost(extToHostR, hostToExtW, sock)
	done := make(chan error, 1)
	go func() {
		done <- host.Run(ctx)
	}()

	go func() {
		for {
			raw, err := ReadNativeMessage(hostToExtR)
			if err != nil {
				return
			}
			var req Request
			_ = json.Unmarshal(raw, &req)
			resp := Response{
				ID:     req.ID,
				OK:     true,
				Result: json.RawMessage(`{"echo":"` + req.Tool + `"}`),
			}
			b, _ := json.Marshal(resp)
			_ = WriteNativeMessage(extToHostW, b)
		}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if IsReachable(sock) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	resp, err := Call(ctx, sock, "browser_navigate", map[string]any{"url": "https://example.com"})
	if err != nil {
		t.Fatalf("Call failed: %v", err)
	}
	if !resp.OK {
		t.Fatalf("expected OK, got error: %s", resp.Error)
	}
	if string(resp.Result) != `{"echo":"browser_navigate"}` {
		t.Fatalf("unexpected result: %s", string(resp.Result))
	}

	_ = extToHostW.Close()
	_ = hostToExtW.Close()
	cancel()
	<-done
}
