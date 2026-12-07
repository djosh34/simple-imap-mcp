package events

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// AdvertiseTransport adds "events": {} to the server capabilities in the
// answer to initialize and server/discover, as OpenAI's docs ask. go-sdk
// has no field for it, so the answer is changed on its way out.
type AdvertiseTransport struct{ mcp.Transport }

func (t AdvertiseTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	c, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &advertiseConn{Connection: c, pending: map[jsonrpc.ID]bool{}}, nil
}

type advertiseConn struct {
	mcp.Connection
	mu      sync.Mutex
	pending map[jsonrpc.ID]bool // ids of initialize and server/discover requests
}

func (c *advertiseConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	m, err := c.Connection.Read(ctx)
	if req, ok := m.(*jsonrpc.Request); ok && err == nil && (req.Method == "initialize" || req.Method == "server/discover") {
		c.mu.Lock()
		c.pending[req.ID] = true
		c.mu.Unlock()
	}
	return m, err
}

func (c *advertiseConn) Write(ctx context.Context, m jsonrpc.Message) error {
	if resp, ok := m.(*jsonrpc.Response); ok {
		c.mu.Lock()
		hit := c.pending[resp.ID]
		delete(c.pending, resp.ID)
		c.mu.Unlock()
		if hit && resp.Error == nil {
			result, err := addEventsCapability(resp.Result)
			if err != nil {
				return err
			}
			resp.Result = result
		}
	}
	return c.Connection.Write(ctx, m)
}

func addEventsCapability(result json.RawMessage) (json.RawMessage, error) {
	var r map[string]json.RawMessage
	if err := json.Unmarshal(result, &r); err != nil {
		return nil, err
	}
	caps := map[string]json.RawMessage{}
	if raw, ok := r["capabilities"]; ok {
		if err := json.Unmarshal(raw, &caps); err != nil {
			return nil, err
		}
	}
	caps["events"] = json.RawMessage("{}")
	b, err := json.Marshal(caps)
	if err != nil {
		return nil, err
	}
	r["capabilities"] = b
	return json.Marshal(r)
}
