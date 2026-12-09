package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

type tools struct{ started chan struct{} }

func (tools) Tools() []Tool {
	return []Tool{{Name: "echo", Description: "Says it back", InputSchema: map[string]any{"type": "object"}}}
}

func (t tools) Call(ctx context.Context, name string, args json.RawMessage) Result {
	switch name {
	case "echo":
		return Result{Text: string(args)}
	case "wait":
		close(t.started)
		<-ctx.Done()
		return Result{Text: "cancelled"}
	}
	return Result{Text: "no tool " + name, IsError: true}
}

func TestServe(t *testing.T) {
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":"two","method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo","arguments":{"a":1}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"nope"}}`,
		`{"jsonrpc":"2.0","id":5,"method":"resources/list"}`,
		`not json`,
	}, "\n") + "\n"
	var out strings.Builder
	srv := Server{Name: "rida", Version: "1", Instructions: "Read first."}
	if err := srv.Serve(context.Background(), strings.NewReader(in), &out, tools{}); err != nil {
		t.Fatal(err)
	}
	got := map[string]map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		id, _ := json.Marshal(m["id"])
		got[string(id)] = m
	}
	if len(got) != 6 {
		t.Fatalf("%d answers: %s", len(got), out.String())
	}
	init := got["1"]["result"].(map[string]any)
	if init["protocolVersion"] != "2025-03-26" || init["instructions"] != "Read first." {
		t.Fatalf("initialize: %v", init)
	}
	if list := got[`"two"`]["result"].(map[string]any)["tools"].([]any); len(list) != 1 {
		t.Fatalf("tools: %v", list)
	}
	call := got["3"]["result"].(map[string]any)
	if call["isError"] != false || call["content"].([]any)[0].(map[string]any)["text"] != `{"a":1}` {
		t.Fatalf("call: %v", call)
	}
	if got["4"]["result"].(map[string]any)["isError"] != true {
		t.Fatalf("no tool: %v", got["4"])
	}
	if got["5"]["error"].(map[string]any)["code"] != float64(codeMethod) {
		t.Fatalf("unknown method: %v", got["5"])
	}
	if got["null"]["error"].(map[string]any)["code"] != float64(codeParse) {
		t.Fatalf("not json: %v", got["null"])
	}
}

func TestCancel(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	h := tools{started: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- Server{Name: "rida"}.Serve(context.Background(), inR, outW, h) }()
	go io.Copy(io.Discard, outR)
	io.WriteString(inW, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"wait"}}`+"\n")
	<-h.started
	io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`+"\n")
	inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a cancelled call kept the server waiting")
	}
}

func TestBridge(t *testing.T) {
	app, bridge := net.Pipe()
	go func() {
		br := bufio.NewReader(app)
		h, err := ReadHello(br)
		if err != nil || h.Agent != "claude-code" || h.Token != "tok" {
			WriteReply(app, HelloReply{Error: "who are you?"})
			app.Close()
			return
		}
		WriteReply(app, HelloReply{OK: true})
		Server{Name: "rida"}.Serve(context.Background(), br, app, tools{})
		app.Close()
	}()
	inR, inW := io.Pipe()
	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	go func() { errc <- Bridge(inR, pw, bridge, Hello{Agent: "claude-code", Token: "tok"}) }()
	go io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n")
	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil || !strings.Contains(line, `"result":{}`) {
		t.Fatalf("%q %v", line, err)
	}
	// The agent going ends the bridge.
	inW.Close()
	select {
	case <-errc:
	case <-time.After(5 * time.Second):
		t.Fatal("the bridge outlived the agent")
	}

	app2, bridge2 := net.Pipe()
	go func() {
		ReadHello(bufio.NewReader(app2))
		WriteReply(app2, HelloReply{Error: "The agent claude-code is paused in Rida."})
		app2.Close()
	}()
	if err := Bridge(strings.NewReader(""), io.Discard, bridge2, Hello{Agent: "x"}); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("refused: %v", err)
	}
}
