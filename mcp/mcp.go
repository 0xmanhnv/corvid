// Package mcp integrates Model Context Protocol tools (FR-10). It speaks
// JSON-RPC 2.0 over a newline-delimited stdio transport to external MCP servers
// and also supports in-process servers (Go functions). Every MCP tool is
// adapted to a tool.CoreTool named mcp__<server>__<tool> (FR-10.2/10.3).
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/0xmanhnv/corvid/llm"
	"github.com/0xmanhnv/corvid/permission"
	"github.com/0xmanhnv/corvid/tool"
)

// ToolName builds the three-segment MCP tool name.
func ToolName(server, name string) string { return "mcp__" + server + "__" + name }

// --- in-process server ---

// InProcessTool is a Go-native tool exposed under the MCP naming convention.
type InProcessTool struct {
	Name        string
	Description string
	Schema      map[string]any
	Handler     func(ctx context.Context, args json.RawMessage) (string, error)
}

// InProcessServer adapts a set of in-process tools to CoreTools (FR-10.3).
func InProcessServer(server string, tools []InProcessTool) []tool.CoreTool {
	out := make([]tool.CoreTool, 0, len(tools))
	for _, it := range tools {
		it := it
		out = append(out, tool.Build(tool.Spec{
			Name:        ToolName(server, it.Name),
			Description: it.Description,
			Schema:      it.Schema,
			Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
				return permission.AskUser("call MCP tool " + ToolName(server, it.Name) + "?")
			},
			Run: func(ctx context.Context, in json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
				text, err := it.Handler(ctx, in)
				if err != nil {
					return tool.Errorf("Error: " + err.Error()), nil
				}
				return tool.Text(tool.Capture(tc, text)), nil
			},
		}))
	}
	return out
}

// --- JSON-RPC transport ---

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int             `json:"id"`
	Method  string          `json:"method"` // set only on a server->client request/notification
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("mcp rpc error %d: %s", e.Code, e.Message) }

// conn is a JSON-RPC 2.0 connection over a newline-delimited byte stream. It is
// transport-agnostic (stdio, pipe, socket) for testability.
type conn struct {
	w       io.Writer
	mu      sync.Mutex
	nextID  int
	pending map[int]chan rpcResponse
	closeCh chan struct{}
	once    sync.Once
}

func newConn(r io.Reader, w io.Writer) *conn {
	c := &conn{w: w, pending: map[int]chan rpcResponse{}, closeCh: make(chan struct{})}
	go c.readLoop(r)
	return c
}

func (c *conn) readLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var resp rpcResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			continue // notifications / non-response frames are ignored
		}
		// A frame carrying a method is a server->client request or notification,
		// never a reply to one of our calls. We implement no server-initiated
		// requests, so drop it; its id lives in a separate space and must never
		// complete a pending client call that happens to share the number.
		if resp.Method != "" {
			continue
		}
		if resp.ID == 0 {
			continue
		}
		c.mu.Lock()
		ch := c.pending[resp.ID]
		delete(c.pending, resp.ID)
		c.mu.Unlock()
		if ch != nil {
			ch <- resp
		}
	}
	c.once.Do(func() { close(c.closeCh) })
}

func (c *conn) notify(method string, params any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writeLocked(rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
}

func (c *conn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan rpcResponse, 1)
	c.pending[id] = ch
	err := c.writeLocked(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closeCh:
		return nil, fmt.Errorf("mcp: connection closed")
	case resp := <-ch:
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	}
}

func (c *conn) writeLocked(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = c.w.Write(data)
	return err
}

// --- client ---

// Client is a connection to one MCP server.
type Client struct {
	server   string
	conn     *conn
	closer   io.Closer
	protocol string // revision the server agreed to in initialize
}

// protocolVersion is the MCP revision corvid offers in the handshake. The
// server replies with the revision it will speak, which we record.
//
// TODO: negotiate against a supported range rather than a single pinned
// revision, and add the Streamable HTTP transport + OAuth — this client is
// stdio / in-process only (see stdio.go).
const protocolVersion = "2025-06-18"

type remoteTool struct {
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	InputSchema  map[string]any `json:"inputSchema"`
	OutputSchema map[string]any `json:"outputSchema,omitempty"`
}

// StructuredContent is the structured result an MCP tool returned next to its
// content, kept as the call's value in tool.Result.Data (raw JSON, as the
// server sent it). The model reads the text content as before; the value is
// for the host and programmatic callers. When the tool declares an
// outputSchema, a value that does not match it is dropped rather than passed
// on with a shape the declaration does not promise.
type StructuredContent json.RawMessage

// initialize performs the MCP handshake: offer our revision, record the one the
// server agrees to, then confirm with the initialized notification.
func (c *Client) initialize(ctx context.Context) error {
	raw, err := c.conn.call(ctx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "corvid", "version": "0.2"},
	})
	if err != nil {
		return err
	}
	var res struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if json.Unmarshal(raw, &res) == nil && res.ProtocolVersion != "" {
		c.protocol = res.ProtocolVersion
	}
	return c.conn.notify("notifications/initialized", map[string]any{})
}

// Caps on tools/list pagination so a server (hostile or buggy) that keeps
// handing back a nextCursor can never loop forever or exhaust memory.
const (
	maxToolPages = 100
	maxTools     = 10000
)

// Tools lists the server's tools and adapts them to CoreTools. It follows the
// nextCursor the MCP spec returns until the pages are exhausted, so tools past
// the first page are not silently lost (bounded by maxToolPages / maxTools).
func (c *Client) Tools(ctx context.Context) ([]tool.CoreTool, error) {
	var out []tool.CoreTool
	cursor := ""
	for page := 0; page < maxToolPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.conn.call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var res struct {
			Tools      []remoteTool `json:"tools"`
			NextCursor string       `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, err
		}
		for _, rt := range res.Tools {
			out = append(out, c.wrap(rt))
			if len(out) >= maxTools {
				return out, nil
			}
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	return out, nil
}

func (c *Client) wrap(rt remoteTool) tool.CoreTool {
	schema := rt.InputSchema
	if schema == nil {
		schema = map[string]any{"type": "object"}
	}
	full := ToolName(c.server, rt.Name)
	return tool.Build(tool.Spec{
		Name:        full,
		Description: rt.Description,
		Schema:      schema,
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.AskUser("call MCP tool " + full + "?")
		},
		Run: func(ctx context.Context, in json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
			var args any
			if len(in) > 0 {
				_ = json.Unmarshal(in, &args)
			}
			raw, err := c.conn.call(ctx, "tools/call", map[string]any{"name": rt.Name, "arguments": args})
			if err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			var res struct {
				Content           []rpcContent    `json:"content"`
				StructuredContent json.RawMessage `json:"structuredContent"`
				IsError           bool            `json:"isError"`
			}
			if err := json.Unmarshal(raw, &res); err != nil {
				return tool.Errorf("Error: bad MCP response: " + err.Error()), nil
			}
			out := tool.Result{Content: toBlocks(tc, res.Content), IsError: res.IsError}
			if v := structured(res.StructuredContent, rt.OutputSchema, res.IsError); v != nil {
				out.Data = v
			}
			return out, nil
		},
	})
}

// rpcContent is one block of a tools/call result. The fields cover the MCP
// content kinds: text, image/audio (base64 in Data), resource_link, and an
// embedded resource (text, or base64 Blob).
type rpcContent struct {
	Type     string       `json:"type"`
	Text     string       `json:"text"`
	Data     string       `json:"data"`
	MimeType string       `json:"mimeType"`
	URI      string       `json:"uri"`
	Resource *rpcResource `json:"resource"`
}

type rpcResource struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType"`
	Text     string `json:"text"`
	Blob     string `json:"blob"`
}

// toBlocks turns a tools/call result's content into llm blocks. Text is kept
// and Captured as before. Image and PDF content a vision model can read are
// carried through losslessly; anything with no block shape (audio, other
// binary) is represented by an explicit marker instead of being silently
// dropped. Adjacent text is coalesced so the all-text case yields one block,
// exactly as before.
func toBlocks(tc *tool.ToolContext, content []rpcContent) []llm.ContentBlock {
	var out []llm.ContentBlock
	var text strings.Builder
	flush := func() {
		if text.Len() == 0 {
			return
		}
		out = append(out, llm.TextBlock(tool.Capture(tc, text.String())))
		text.Reset()
	}
	for _, c := range content {
		switch c.Type {
		case "text", "":
			text.WriteString(c.Text)
		case "image", "audio":
			if blk, ok := binaryBlock(c.Type, c.MimeType, c.Data); ok {
				flush()
				out = append(out, blk)
			} else {
				text.WriteString(marker(c.Type, c.MimeType, c.URI, len(c.Data)))
			}
		case "resource_link":
			text.WriteString(marker("resource link", c.MimeType, c.URI, 0))
		case "resource":
			if c.Resource == nil {
				continue
			}
			switch {
			case c.Resource.Text != "":
				text.WriteString(c.Resource.Text)
			default:
				if blk, ok := binaryBlock("", c.Resource.MimeType, c.Resource.Blob); ok {
					flush()
					out = append(out, blk)
				} else {
					text.WriteString(marker("embedded resource", c.Resource.MimeType, c.Resource.URI, len(c.Resource.Blob)))
				}
			}
		default:
			text.WriteString(marker("unsupported "+c.Type, c.MimeType, c.URI, 0))
		}
	}
	flush()
	if len(out) == 0 { // keep the old shape: always at least one block
		out = append(out, llm.TextBlock(""))
	}
	return out
}

// binaryBlock carries base64 content a vision model reads: a raster image or a
// PDF. ok is false for anything else, which the caller marks rather than drops.
func binaryBlock(kind, mime, data string) (llm.ContentBlock, bool) {
	if data == "" {
		return llm.ContentBlock{}, false
	}
	switch {
	case kind == "image" || strings.HasPrefix(mime, "image/"):
		if mime == "" {
			mime = "image/png"
		}
		return llm.ImageBlock(mime, data), true
	case mime == "application/pdf":
		return llm.DocumentBlock(mime, data), true
	}
	return llm.ContentBlock{}, false
}

// marker is the text stand-in for content no llm block can carry, so it is
// noted rather than lost.
func marker(kind, mime, uri string, bytes int) string {
	s := "[" + kind
	if mime != "" {
		s += " " + mime
	}
	if uri != "" {
		s += " " + uri
	}
	if bytes > 0 {
		s += fmt.Sprintf(", %d base64 bytes omitted", bytes)
	}
	return s + "]"
}

// structured returns the value to keep from a tools/call result, or nil: none
// was sent, it was JSON null, or it fails the tool's declared outputSchema (an
// error result is not held to the schema).
func structured(raw json.RawMessage, schema map[string]any, isError bool) StructuredContent {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if schema != nil && !isError {
		if err := tool.ValidateInput(schema, raw); err != nil {
			return nil
		}
	}
	return StructuredContent(append(json.RawMessage(nil), raw...))
}

// Close shuts down the client's transport.
func (c *Client) Close() error {
	if c.closer != nil {
		return c.closer.Close()
	}
	return nil
}
