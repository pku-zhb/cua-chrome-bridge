package bridge

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

const (
	NativeHostName = "com.cuachromebridge.host"
	ExtensionID    = "fpcdnkahmnejhmilncjbjmmdablmhkok"
	MaxMessageSize = 64 * 1024 * 1024 // 64 MiB for large screenshots
)

type Request struct {
	ID   string         `json:"id"`
	Tool string         `json:"tool"`
	Args map[string]any `json:"args,omitempty"`
}

type Response struct {
	ID     string          `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

func SocketPath() string {
	if p := os.Getenv("CUA_CHROME_BRIDGE_SOCK"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Caches", "cua-chrome-bridge", "bridge.sock")
	}
	if xdg := os.Getenv("XDG_CACHE_HOME"); xdg != "" {
		return filepath.Join(xdg, "cua-chrome-bridge", "bridge.sock")
	}
	return filepath.Join(home, ".cache", "cua-chrome-bridge", "bridge.sock")
}

// WriteNativeMessage writes a Chrome Native Messaging frame (uint32 LE length + JSON).
func WriteNativeMessage(w io.Writer, payload []byte) error {
	if len(payload) > MaxMessageSize {
		return fmt.Errorf("payload too large: %d", len(payload))
	}
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// ReadNativeMessage reads a Chrome Native Messaging frame (uint32 LE length + JSON).
func ReadNativeMessage(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(hdr[:])
	if n == 0 || n > MaxMessageSize {
		return nil, fmt.Errorf("invalid native message size: %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// NativeHost bridges Chrome Native Messaging stdio to a local Unix socket server.
type NativeHost struct {
	in      io.Reader
	out     io.Writer
	outMu   sync.Mutex
	sock    string
	pending sync.Map // id -> chan Response
	seq     atomic.Uint64
}

func NewNativeHost(in io.Reader, out io.Writer, sockPath string) *NativeHost {
	return &NativeHost{in: in, out: out, sock: sockPath}
}

func (h *NativeHost) Run(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Dir(h.sock), 0o700); err != nil {
		return err
	}
	_ = os.Remove(h.sock)
	ln, err := net.Listen("unix", h.sock)
	if err != nil {
		return err
	}
	_ = os.Chmod(h.sock, 0o600)
	defer func() {
		ln.Close()
		_ = os.Remove(h.sock)
	}()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go h.handleConn(ctx, conn)
		}
	}()

	go func() {
		<-ctx.Done()
		ln.Close()
	}()

	for {
		raw, err := ReadNativeMessage(h.in)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		var resp Response
		if err := json.Unmarshal(raw, &resp); err != nil {
			continue
		}
		if chVal, ok := h.pending.LoadAndDelete(resp.ID); ok {
			ch := chVal.(chan Response)
			select {
			case ch <- resp:
			default:
			}
		}
	}
}

func (h *NativeHost) handleConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(45 * time.Second))
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), MaxMessageSize)
	if !scanner.Scan() {
		return
	}
	var req Request
	if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
		writeJSONLine(conn, Response{OK: false, Error: "invalid request JSON: " + err.Error()})
		return
	}
	req.ID = fmt.Sprintf("req_%d_%d", time.Now().UnixNano(), h.seq.Add(1))
	ch := make(chan Response, 1)
	h.pending.Store(req.ID, ch)
	defer h.pending.Delete(req.ID)

	raw, err := json.Marshal(req)
	if err != nil {
		writeJSONLine(conn, Response{ID: req.ID, OK: false, Error: err.Error()})
		return
	}
	h.outMu.Lock()
	err = WriteNativeMessage(h.out, raw)
	h.outMu.Unlock()
	if err != nil {
		writeJSONLine(conn, Response{ID: req.ID, OK: false, Error: "extension write failed: " + err.Error()})
		return
	}

	select {
	case resp := <-ch:
		writeJSONLine(conn, resp)
	case <-time.After(35 * time.Second):
		writeJSONLine(conn, Response{ID: req.ID, OK: false, Error: "timeout waiting for Chrome extension"})
	case <-ctx.Done():
		writeJSONLine(conn, Response{ID: req.ID, OK: false, Error: "native host shutting down"})
	}
}

func writeJSONLine(w io.Writer, resp Response) {
	b, _ := json.Marshal(resp)
	b = append(b, '\n')
	_, _ = w.Write(b)
}

// Call sends one tool call over the local Unix socket to the running Chrome extension.
func Call(ctx context.Context, sockPath, tool string, args map[string]any) (Response, error) {
	var d net.Dialer
	d.Timeout = 2 * time.Second
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return Response{}, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(40 * time.Second))
	}
	req := Request{Tool: tool, Args: args}
	raw, err := json.Marshal(req)
	if err != nil {
		return Response{}, err
	}
	raw = append(raw, '\n')
	if _, err := conn.Write(raw); err != nil {
		return Response{}, err
	}
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), MaxMessageSize)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return Response{}, err
		}
		return Response{}, io.EOF
	}
	var resp Response
	if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
		return Response{}, err
	}
	return resp, nil
}

// IsReachable pings the extension bridge with a short timeout.
func IsReachable(sockPath string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	resp, err := Call(ctx, sockPath, "ping", nil)
	return err == nil && resp.OK
}
