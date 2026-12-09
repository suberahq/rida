package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"github.com/suberahq/rida/internal/mcp"
	"github.com/suberahq/rida/internal/store"
)

// runMCP is `rida mcp --agent <id>`: it connects an agent, speaking MCP on
// stdin and stdout, to the Rida app, which serves the tools. The agent's
// token comes from RIDA_AGENT_TOKEN. It returns the exit code.
func runMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rida mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	agent := fs.String("agent", "", "the agent's ID, from Rida's Agents page")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *agent == "" {
		fmt.Fprintln(stderr, "rida mcp: say which agent this is with --agent; Rida's Agents page shows the settings to paste.")
		return 2
	}
	token := os.Getenv("RIDA_AGENT_TOKEN")
	if token == "" {
		fmt.Fprintln(stderr, "rida mcp: RIDA_AGENT_TOKEN is not set; copy the agent's settings from Rida's Agents page.")
		return 2
	}
	dir, err := store.DefaultDir()
	if err != nil {
		fmt.Fprintln(stderr, "rida mcp:", err)
		return 1
	}
	conn, err := net.DialTimeout("unix", MCPSocket(dir), 2*time.Second)
	if err != nil {
		fmt.Fprintln(stderr, "rida mcp: Rida is not running. Open Rida, then reconnect this MCP server.")
		return 1
	}
	if err := mcp.Bridge(stdin, stdout, conn, mcp.Hello{Agent: *agent, Token: token}); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
		fmt.Fprintln(stderr, "rida mcp:", err)
		return 1
	}
	return 0
}
