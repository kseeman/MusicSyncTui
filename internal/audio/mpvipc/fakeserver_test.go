package mpvipc

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// fakeMPV is an in-test unix-socket server that speaks mpv's line-delimited
// JSON IPC protocol well enough to exercise the client without a real mpv
// binary (mpv is intentionally absent in this environment).
//
// By default it echoes a {"error":"success", request_id} reply for every
// command and records the commands it saw. Tests can override handling per
// command name, inject malformed lines, drop replies (to test timeouts) or
// emit asynchronous property-change / end-file events.
type fakeMPV struct {
	t    *testing.T
	ln   net.Listener
	path string

	wg        sync.WaitGroup
	closeOnce sync.Once

	mu       sync.Mutex
	commands [][]any
	conns    []net.Conn

	// handler, if set, decides the reply for a parsed command. Returning
	// (nil,false) means "send the default success reply"; returning
	// (resp,true) sends resp verbatim (resp may omit request_id, the server
	// fills it). Returning (nil,true) sends NOTHING (simulates a lost reply).
	handler func(reqID uint64, cmd []any) (map[string]any, bool)
}

func newFakeMPV(t *testing.T) *fakeMPV {
	t.Helper()
	dir := t.TempDir()
	// Keep the socket path short; unix sun_path is ~104 bytes.
	path := filepath.Join(dir, "m.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	f := &fakeMPV{t: t, ln: ln, path: path}
	f.wg.Add(1)
	go f.acceptLoop()
	t.Cleanup(f.Close)
	return f
}

func (f *fakeMPV) acceptLoop() {
	defer f.wg.Done()
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		f.conns = append(f.conns, conn)
		f.mu.Unlock()
		f.wg.Add(1)
		go f.serve(conn)
	}
}

func (f *fakeMPV) serve(conn net.Conn) {
	defer f.wg.Done()
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		var req struct {
			Command   []any  `json:"command"`
			RequestID uint64 `json:"request_id"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		f.mu.Lock()
		f.commands = append(f.commands, req.Command)
		h := f.handler
		f.mu.Unlock()

		if h != nil {
			resp, custom := h(req.RequestID, req.Command)
			if custom {
				if resp == nil {
					continue // simulate a dropped/never-sent reply
				}
				resp["request_id"] = req.RequestID
				f.writeJSON(conn, resp)
				continue
			}
		}
		f.writeJSON(conn, map[string]any{
			"error":      "success",
			"data":       nil,
			"request_id": req.RequestID,
		})
	}
}

func (f *fakeMPV) writeJSON(conn net.Conn, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		f.t.Errorf("fakeMPV marshal: %v", err)
		return
	}
	b = append(b, '\n')
	if _, err := conn.Write(b); err != nil {
		return
	}
}

// writeRaw writes an arbitrary line (used for malformed-line tests and async
// events) to every connected client.
func (f *fakeMPV) writeRaw(line string) {
	f.mu.Lock()
	conns := append([]net.Conn(nil), f.conns...)
	f.mu.Unlock()
	for _, c := range conns {
		_, _ = c.Write([]byte(line + "\n"))
	}
}

// emitPropertyChange sends an async property-change event for observe id.
func (f *fakeMPV) emitPropertyChange(id uint64, name string, data any) {
	b, _ := json.Marshal(map[string]any{
		"event": "property-change",
		"id":    id,
		"name":  name,
		"data":  data,
	})
	f.writeRaw(string(b))
}

// emitEvent sends a generic async event (e.g. end-file).
func (f *fakeMPV) emitEvent(name, reason string) {
	b, _ := json.Marshal(map[string]any{"event": name, "reason": reason})
	f.writeRaw(string(b))
}

func (f *fakeMPV) seenCommands() [][]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]any, len(f.commands))
	copy(out, f.commands)
	return out
}

func (f *fakeMPV) setHandler(h func(reqID uint64, cmd []any) (map[string]any, bool)) {
	f.mu.Lock()
	f.handler = h
	f.mu.Unlock()
}

func (f *fakeMPV) closeConns() {
	f.mu.Lock()
	conns := append([]net.Conn(nil), f.conns...)
	f.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (f *fakeMPV) Close() {
	f.closeOnce.Do(func() {
		_ = f.ln.Close()
		f.closeConns()
		f.wg.Wait()
		_ = os.Remove(f.path)
	})
}
