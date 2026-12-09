// Package mcp serves tools to an agent over the Model Context Protocol:
// JSON-RPC 2.0, one message per line.
//
// Rida serves it from the app, on a socket only the user can open. The
// agent starts `rida mcp --agent <id>`, which bridges its stdin and stdout
// to that socket after saying which agent it is.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
)

// ProtocolVersion is the newest MCP revision served.
const ProtocolVersion = "2025-06-18"

var versions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// maxMessage bounds one message, in bytes.
const maxMessage = 8 << 20

// Tool is a tool as an agent sees it.
type Tool struct {
	Name        string         `json:"name"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations *Annotations   `json:"annotations,omitempty"`
}

// Annotations hint at what a tool does.
type Annotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

// Result is what a tool call returns: text, and whether it failed.
type Result struct {
	Text    string
	IsError bool
}

// Handler lists and calls the tools.
type Handler interface {
	Tools() []Tool
	Call(ctx context.Context, name string, args json.RawMessage) Result
}

// Server is what the server says it is.
type Server struct {
	Name         string
	Version      string
	Instructions string
}

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

const (
	codeParse    = -32700
	codeInvalid  = -32600
	codeMethod   = -32601
	codeParams   = -32602
	codeInternal = -32603
)

// readLine reads one line, refusing one longer than maxMessage.
func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		part, err := r.ReadSlice('\n')
		line = append(line, part...)
		if len(line) > maxMessage {
			return nil, errors.New("message too long")
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		return line, err
	}
}

// Serve answers messages from r on w until r ends or ctx is done. Tool
// calls run side by side; a cancelled request's call is cancelled.
func (s Server) Serve(ctx context.Context, r io.Reader, w io.Writer, h Handler) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	// Calls still running when the agent goes are cancelled, then waited for.
	defer func() {
		cancel()
		wg.Wait()
	}()
	br, ok := r.(*bufio.Reader)
	if !ok {
		br = bufio.NewReaderSize(r, 64<<10)
	}
	var wmu sync.Mutex
	send := func(m message) {
		m.JSONRPC = "2.0"
		b, err := json.Marshal(m)
		if err != nil {
			b, _ = json.Marshal(message{JSONRPC: "2.0", ID: m.ID, Error: &rpcError{codeInternal, err.Error()}})
		}
		wmu.Lock()
		defer wmu.Unlock()
		_, _ = w.Write(append(b, '\n'))
	}
	var cmu sync.Mutex
	calls := map[string]context.CancelFunc{}
	go func() {
		<-ctx.Done()
		if c, ok := r.(io.Closer); ok {
			_ = c.Close()
		}
	}()

	for {
		line, err := readLine(br)
		if len(strings.TrimSpace(string(line))) > 0 {
			s.handle(ctx, line, h, send, &cmu, calls, &wg)
		}
		if err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
}

func (s Server) handle(ctx context.Context, line []byte, h Handler, send func(message), cmu *sync.Mutex, calls map[string]context.CancelFunc, wg *sync.WaitGroup) {
	var m message
	if err := json.Unmarshal(line, &m); err != nil {
		send(message{ID: json.RawMessage("null"), Error: &rpcError{codeParse, "not JSON: " + err.Error()}})
		return
	}
	if m.Method == "" {
		return // a response to a request of ours; none are sent
	}
	notification := len(m.ID) == 0
	reply := func(result any) {
		if !notification {
			send(message{ID: m.ID, Result: result})
		}
	}
	fail := func(code int, msg string) {
		if !notification {
			send(message{ID: m.ID, Error: &rpcError{code, msg}})
		}
	}
	switch m.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(m.Params, &p)
		v := ProtocolVersion
		if slices.Contains(versions, p.ProtocolVersion) {
			v = p.ProtocolVersion
		}
		res := map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": s.Name, "version": s.Version},
		}
		if s.Instructions != "" {
			res["instructions"] = s.Instructions
		}
		reply(res)
	case "ping":
		reply(map[string]any{})
	case "tools/list":
		tools := h.Tools()
		if tools == nil {
			tools = []Tool{}
		}
		reply(map[string]any{"tools": tools})
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil || p.Name == "" {
			fail(codeParams, "tools/call needs a tool name")
			return
		}
		if len(p.Arguments) == 0 || string(p.Arguments) == "null" {
			p.Arguments = json.RawMessage("{}")
		}
		cctx, cancel := context.WithCancel(ctx)
		key := string(m.ID)
		cmu.Lock()
		calls[key] = cancel
		cmu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				cmu.Lock()
				delete(calls, key)
				cmu.Unlock()
				cancel()
			}()
			res := h.Call(cctx, p.Name, p.Arguments)
			if cctx.Err() != nil && ctx.Err() == nil {
				return // cancelled: no answer is expected
			}
			reply(map[string]any{
				"content": []map[string]any{{"type": "text", "text": res.Text}},
				"isError": res.IsError,
			})
		}()
	case "notifications/cancelled":
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(m.Params, &p) == nil {
			cmu.Lock()
			if c, ok := calls[string(p.RequestID)]; ok {
				c()
			}
			cmu.Unlock()
		}
	case "notifications/initialized":
	default:
		if strings.HasPrefix(m.Method, "notifications/") {
			return
		}
		fail(codeMethod, fmt.Sprintf("Rida does not serve %s", m.Method))
	}
}

// Hello is the first line the bridge sends: which agent it is.
type Hello struct {
	Agent string `json:"agent,omitempty"`
	Token string `json:"token,omitempty"`
	// CLI is true for Rida's own command line, handing a request to the
	// app; it is the user's, and needs no agent.
	CLI bool `json:"cli,omitempty"`
}

// HelloReply answers Hello: Error is why the agent may not connect.
type HelloReply struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// ReadHello reads the bridge's Hello from r.
func ReadHello(r *bufio.Reader) (Hello, error) {
	var h Hello
	line, err := readLine(r)
	if err != nil && len(line) == 0 {
		return h, err
	}
	if err := json.Unmarshal(line, &h); err != nil {
		return h, errors.New("the bridge did not say which agent it is")
	}
	return h, nil
}

// WriteReply answers a Hello.
func WriteReply(w io.Writer, reply HelloReply) error {
	b, _ := json.Marshal(reply)
	_, err := w.Write(append(b, '\n'))
	return err
}

// Bridge connects an agent's stdin and stdout to Rida's socket: it says
// hello, and once Rida accepts, copies messages both ways until either
// side ends.
func Bridge(in io.Reader, out io.Writer, conn io.ReadWriteCloser, hello Hello) error {
	b, _ := json.Marshal(hello)
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return err
	}
	br := bufio.NewReader(conn)
	line, err := readLine(br)
	if err != nil && len(line) == 0 {
		return fmt.Errorf("Rida closed the connection: %w", err)
	}
	var reply HelloReply
	if err := json.Unmarshal(line, &reply); err != nil {
		return errors.New("Rida answered in a way this bridge does not understand")
	}
	if !reply.OK {
		return errors.New(reply.Error)
	}
	done := make(chan error, 2)
	go func() {
		_, err := io.Copy(conn, in)
		done <- err
	}()
	go func() {
		_, err := io.Copy(out, br)
		done <- err
	}()
	err = <-done
	_ = conn.Close()
	return err
}
