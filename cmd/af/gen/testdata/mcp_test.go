package tasks

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
)

func TestConsumer(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := NewFastCodeMCPServer(nil, "1"); err == nil {
		t.Fatal("nil dispatcher")
	}
	calls := 0
	d := &FastCodeDispatcher{CodeTask: func(_ context.Context, task string) (string, error) {
		calls++
		return "done " + task, nil
	}}
	s, err := NewFastCodeMCPServer(d, "1")
	must(err)
	c, err := client.NewInProcessClient(s)
	must(err)
	ctx := t.Context()
	must(c.Start(ctx))
	t.Cleanup(func() { _ = c.Close() })
	init := mcp.InitializeRequest{}
	init.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	init.Params.ClientInfo = mcp.Implementation{Name: "consumer", Version: "1"}
	_, err = c.Initialize(ctx, init)
	must(err)
	list, err := c.ListTools(ctx, mcp.ListToolsRequest{})
	must(err)
	if len(list.Tools) != len(FastCodeToolsetSpecs) {
		t.Fatal(list.Tools)
	}
	req := mcp.CallToolRequest{}
	req.Params.Name = "code_task"
	req.Params.Arguments = map[string]any{}
	bad, err := c.CallTool(ctx, req)
	must(err)
	if !bad.IsError || calls != 0 {
		t.Fatal("invalid arguments dispatched")
	}
	req.Params.Arguments = map[string]any{"task": "hello"}
	good, err := c.CallTool(ctx, req)
	must(err)
	if good.IsError || calls != 1 || good.Content[0].(mcp.TextContent).Text != "done hello" {
		t.Fatal(good, calls)
	}
}
