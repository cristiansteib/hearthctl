package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
)

func testServer() *Server {
	return &Server{
		Name: "test", Version: "1.0", Instructions: "be nice",
		Tools: []Tool{{
			Name: "echo", InputSchema: map[string]any{"type": "object"},
			Annotations: &Annotations{ReadOnlyHint: true},
		}},
		Call: func(_ context.Context, name string, args map[string]any) (*CallResult, error) {
			if args["fail"] == true {
				return TextResult(map[string]any{"error": map[string]any{"code": "x"}}, true), nil
			}
			return TextResult(map[string]any{"echo": args}, false), nil
		},
	}
}

// session runs Serve over pipes and returns a send/receive pair.
type session struct {
	t    *testing.T
	in   *io.PipeWriter
	out  *bufio.Reader
	done chan error
}

func newSession(t *testing.T, s *Server) *session {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), inR, outW); outW.Close() }()
	return &session{t: t, in: inW, out: bufio.NewReader(outR), done: done}
}

func (s *session) send(line string) {
	s.t.Helper()
	if _, err := io.WriteString(s.in, line+"\n"); err != nil {
		s.t.Fatal(err)
	}
}

func (s *session) recv() map[string]any {
	s.t.Helper()
	line, err := s.out.ReadBytes('\n')
	if err != nil {
		s.t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(line, &m); err != nil {
		s.t.Fatalf("not JSON: %q", line)
	}
	return m
}

func (s *session) call(line string) map[string]any { s.send(line); return s.recv() }

func errCode(m map[string]any) int {
	e, _ := m["error"].(map[string]any)
	if e == nil {
		return 0
	}
	return int(e["code"].(float64))
}

func TestInitializeNegotiation(t *testing.T) {
	s := newSession(t, testServer())
	for _, c := range []struct{ ask, want string }{
		{"2025-03-26", "2025-03-26"}, {"2024-11-05", "2024-11-05"}, {"2025-06-18", "2025-06-18"}, {"1999-01-01", LatestProtocolVersion},
	} {
		r := s.call(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + c.ask + `","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
		res := r["result"].(map[string]any)
		if res["protocolVersion"] != c.want || res["instructions"] != "be nice" {
			t.Errorf("%s: %v", c.ask, res)
		}
		caps := res["capabilities"].(map[string]any)["tools"].(map[string]any)
		if caps["listChanged"] != false || res["serverInfo"].(map[string]any)["name"] != "test" {
			t.Errorf("caps/serverInfo: %v", res)
		}
	}
	s.in.Close()
	if err := <-s.done; err != nil {
		t.Fatalf("EOF should end cleanly: %v", err)
	}
}

func TestListAndCall(t *testing.T) {
	s := newSession(t, testServer())
	s.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	s.send(`{"jsonrpc":"2.0","method":"notifications/whatever","params":{}}`)
	r := s.call(`{"jsonrpc":"2.0","id":"a","method":"tools/list"}`)
	if r["id"] != "a" {
		t.Fatalf("notifications must not be answered; got %v", r)
	}
	tools := r["result"].(map[string]any)["tools"].([]any)
	tool := tools[0].(map[string]any)
	ann := tool["annotations"].(map[string]any)
	if tool["name"] != "echo" || ann["readOnlyHint"] != true || ann["destructiveHint"] != false {
		t.Fatalf("tool: %v", tool)
	}
	r = s.call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{"x":1}}}`)
	res := r["result"].(map[string]any)
	sc := res["structuredContent"].(map[string]any)["echo"].(map[string]any)
	text := res["content"].([]any)[0].(map[string]any)
	if res["isError"] != false || sc["x"] != float64(1) || text["type"] != "text" || !strings.Contains(text["text"].(string), `"x":1`) {
		t.Fatalf("call: %v", r)
	}
	r = s.call(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo","arguments":{"fail":true}}}`)
	if r["result"].(map[string]any)["isError"] != true {
		t.Fatalf("isError: %v", r)
	}
	r = s.call(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"echo"}}`)
	if r["result"] == nil {
		t.Fatalf("missing arguments must be accepted: %v", r)
	}
	r = s.call(`{"jsonrpc":"2.0","id":5,"method":"ping"}`)
	if _, ok := r["result"].(map[string]any); !ok {
		t.Fatalf("ping: %v", r)
	}
	s.in.Close()
	<-s.done
}

func TestErrors(t *testing.T) {
	s := newSession(t, testServer())
	cases := []struct {
		line string
		code int
	}{
		{`{not json`, CodeParseError},
		{`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, CodeInvalidRequest},
		{`{"jsonrpc":"1.0","id":1,"method":"ping"}`, CodeInvalidRequest},
		{`{"jsonrpc":"2.0","id":1}`, CodeInvalidRequest},
		{`{"jsonrpc":"2.0","id":null,"method":"ping"}`, CodeInvalidRequest},
		{`{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, CodeMethodNotFound},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nope"}}`, CodeInvalidParams},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":5}}`, CodeInvalidParams},
	}
	for _, c := range cases {
		if r := s.call(c.line); errCode(r) != c.code {
			t.Errorf("%s: want %d got %v", c.line, c.code, r)
		}
	}
	// A client response (we never send requests) is ignored; the next answer is ping's.
	s.send(`{"jsonrpc":"2.0","id":99,"result":{}}`)
	if r := s.call(`{"jsonrpc":"2.0","id":7,"method":"ping"}`); r["id"] != float64(7) {
		t.Fatalf("got %v", r)
	}
	s.in.Close()
	<-s.done
}

func TestContextCancel(t *testing.T) {
	inR, _ := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- testServer().Serve(ctx, inR, io.Discard) }()
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("want ctx error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return on cancel")
	}
}
