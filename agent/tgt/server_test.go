package tgt

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// srvReq is a request as the test server read it, with the number of the
// connection it came on (from 1, in accept order).
type srvReq struct {
	Conn    int
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	// HasParams says whether the request had a params member at all.
	HasParams bool
}

// srvAnswer is what the server does with a request: answer Result, or the
// error Code and Message when Code is not 0; first wait for Wait to close,
// when set; Drop closes the connection unanswered; Split writes the answer
// in two pieces with a pause between; Foreign answers first with another id.
type srvAnswer struct {
	Result  any
	Code    int
	Message string
	Wait    <-chan struct{}
	Drop    bool
	Split   bool
	Foreign bool
}

// testServer is a small JSON-RPC server on a Unix socket that plays dnv_tgt
// as SPDK frames it: JSON values read back to back, one object written per
// answer and a newline after it.
type testServer struct {
	t       *testing.T
	path    string
	ln      net.Listener
	handler func(srvReq) srvAnswer

	mu     sync.Mutex
	conns  int
	open   map[int]bool
	reqs   []srvReq
	notify chan srvReq
	wg     sync.WaitGroup
}

// sockPath is a socket path short enough for a Unix socket.
func sockPath(t *testing.T) string {
	dir := t.TempDir()
	if len(dir) > 80 {
		d, err := os.MkdirTemp("/tmp", "tgt")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		dir = d
	}
	return filepath.Join(dir, "tgt.sock")
}

func newTestServer(t *testing.T, handler func(srvReq) srvAnswer) *testServer {
	t.Helper()
	return newTestServerAt(t, sockPath(t), handler)
}

// newTestServerAt is a test server on the socket path.
func newTestServerAt(t *testing.T, path string, handler func(srvReq) srvAnswer) *testServer {
	t.Helper()
	s := &testServer{t: t, path: path, handler: handler, open: map[int]bool{},
		notify: make(chan srvReq, 1024)}
	ln, err := net.Listen("unix", s.path)
	if err != nil {
		t.Fatal(err)
	}
	s.ln = ln
	s.wg.Add(1)
	go s.accept()
	t.Cleanup(s.close)
	return s
}

func (s *testServer) close() {
	s.ln.Close()
	s.wg.Wait()
}

func (s *testServer) accept() {
	defer s.wg.Done()
	var conns []net.Conn
	var cwg sync.WaitGroup
	defer func() {
		for _, c := range conns {
			c.Close()
		}
		cwg.Wait()
	}()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns++
		id := s.conns
		s.open[id] = true
		s.mu.Unlock()
		conns = append(conns, c)
		cwg.Add(1)
		go func() {
			defer cwg.Done()
			s.serve(id, c)
		}()
	}
}

func (s *testServer) serve(id int, c net.Conn) {
	defer func() {
		c.Close()
		s.mu.Lock()
		s.open[id] = false
		s.mu.Unlock()
	}()
	dec := json.NewDecoder(c)
	for {
		var raw map[string]json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return
		}
		b, _ := json.Marshal(raw)
		var r srvReq
		if err := json.Unmarshal(b, &r); err != nil {
			s.t.Errorf("server: a request that does not decode: %s", b)
			return
		}
		_, r.HasParams = raw["params"]
		r.Conn = id
		s.mu.Lock()
		s.reqs = append(s.reqs, r)
		s.mu.Unlock()
		s.notify <- r
		a := s.handler(r)
		if a.Wait != nil {
			<-a.Wait
		}
		if a.Drop {
			return
		}
		if a.Foreign {
			if !s.write(c, []byte(`{"jsonrpc":"2.0","id":999999,"result":"not yours"}`+"\n"), false) {
				return
			}
		}
		resp := map[string]any{"jsonrpc": "2.0", "id": r.ID}
		if a.Code != 0 {
			resp["error"] = map[string]any{"code": a.Code, "message": a.Message}
		} else {
			resp["result"] = a.Result
		}
		out, err := json.Marshal(resp)
		if err != nil {
			s.t.Errorf("server: marshal: %v", err)
			return
		}
		if !s.write(c, append(out, '\n'), a.Split) {
			return
		}
	}
}

func (s *testServer) write(c net.Conn, b []byte, split bool) bool {
	if split {
		h := len(b) / 2
		if _, err := c.Write(b[:h]); err != nil {
			return false
		}
		time.Sleep(20 * time.Millisecond)
		b = b[h:]
	}
	_, err := c.Write(b)
	return err == nil
}

// requests are the requests read so far.
func (s *testServer) requests() []srvReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]srvReq(nil), s.reqs...)
}

// connCount is the number of connections accepted so far.
func (s *testServer) connCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns
}

// isOpen says whether the server still serves connection id.
func (s *testServer) isOpen(id int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.open[id]
}

// await waits for the next request the server reads.
func (s *testServer) await(t *testing.T) srvReq {
	t.Helper()
	select {
	case r := <-s.notify:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("no request reached the server")
		return srvReq{}
	}
}

// eventually waits until cond holds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("not reached: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
