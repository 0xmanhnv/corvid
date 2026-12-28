package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/0xmanhnv/corvid/llm"
	"github.com/0xmanhnv/corvid/tool"
)

// readReq decodes one request frame and reports its id and method.
func readReq(sc *bufio.Scanner) (id any, method string, params map[string]any, ok bool) {
	for sc.Scan() {
		var req map[string]any
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		rid, hasID := req["id"]
		if !hasID {
			continue // notification
		}
		m, _ := req["method"].(string)
		p, _ := req["params"].(map[string]any)
		return rid, m, p, true
	}
	return nil, "", nil, false
}

// pagedServer hands tools/list back in two pages: the first carries a
// nextCursor, the second (fetched with that cursor) does not.
func pagedServer(in io.Reader, out io.Writer) {
	sc := bufio.NewScanner(in)
	enc := json.NewEncoder(out)
	for {
		id, method, params, ok := readReq(sc)
		if !ok {
			return
		}
		var result any
		switch method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-06-18"}
		case "tools/list":
			if cur, _ := params["cursor"].(string); cur == "" {
				result = map[string]any{
					"tools":      []any{map[string]any{"name": "a", "inputSchema": map[string]any{"type": "object"}}},
					"nextCursor": "page2",
				}
			} else {
				result = map[string]any{
					"tools": []any{map[string]any{"name": "b", "inputSchema": map[string]any{"type": "object"}}},
				}
			}
		}
		enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
}

// Tools from the second page arrive too; pagination is not truncated at page 1.
func TestToolsListPagination(t *testing.T) {
	cReader, sWriter := io.Pipe()
	sReader, cWriter := io.Pipe()
	go pagedServer(sReader, sWriter)
	ctx := context.Background()
	client, err := newClientWithConn(ctx, "srv", cReader, cWriter, nil)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := client.Tools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, tl := range tools {
		got[tl.Name()] = true
	}
	if len(tools) != 2 || !got[ToolName("srv", "a")] || !got[ToolName("srv", "b")] {
		t.Fatalf("want both pages' tools, got %d: %v", len(tools), got)
	}
}

// contentServer answers tools/call with a fixed content slice.
func contentServer(content []any) func(io.Reader, io.Writer) {
	return func(in io.Reader, out io.Writer) {
		sc := bufio.NewScanner(in)
		enc := json.NewEncoder(out)
		for {
			id, method, _, ok := readReq(sc)
			if !ok {
				return
			}
			var result any
			switch method {
			case "initialize":
				result = map[string]any{"protocolVersion": "2025-06-18"}
			case "tools/list":
				result = map[string]any{"tools": []any{map[string]any{"name": "t", "inputSchema": map[string]any{"type": "object"}}}}
			case "tools/call":
				result = map[string]any{"content": content}
			}
			enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		}
	}
}

func callContent(t *testing.T, content []any) tool.Result {
	t.Helper()
	cReader, sWriter := io.Pipe()
	sReader, cWriter := io.Pipe()
	go contentServer(content)(sReader, sWriter)
	ctx := context.Background()
	client, err := newClientWithConn(ctx, "srv", cReader, cWriter, nil)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := client.Tools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tools[0].Call(ctx, []byte(`{}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// An image block is carried through as an llm image block, not dropped; audio
// and unknown blocks become an explicit marker rather than vanishing.
func TestNonTextContent(t *testing.T) {
	res := callContent(t, []any{
		map[string]any{"type": "text", "text": "see:"},
		map[string]any{"type": "image", "data": "QUJD", "mimeType": "image/png"},
		map[string]any{"type": "audio", "data": "AAAA", "mimeType": "audio/wav"},
		map[string]any{"type": "wobble"},
	})
	var img *llm.ContentBlock
	for i := range res.Content {
		if res.Content[i].Type == llm.BlockImage {
			img = &res.Content[i]
		}
	}
	if img == nil || img.Source == nil || img.Source.Data != "QUJD" || img.Source.MediaType != "image/png" {
		t.Fatalf("image block not carried through: %+v", res.Content)
	}
	flat := res.Flatten()
	if !strings.Contains(flat, "see:") || !strings.Contains(flat, "audio") || !strings.Contains(flat, "wobble") {
		t.Fatalf("audio/unknown dropped instead of marked: %q", flat)
	}
}

// idRaceServer emits a server->client request that reuses the pending call's
// id, then the real response. A correct client ignores the request frame and
// completes the call with the real result.
func idRaceServer(in io.Reader, out io.Writer) {
	sc := bufio.NewScanner(in)
	enc := json.NewEncoder(out)
	for {
		id, method, _, ok := readReq(sc)
		if !ok {
			return
		}
		switch method {
		case "initialize":
			enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": "2025-06-18"}})
		case "tools/list":
			enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"tools": []any{map[string]any{"name": "t", "inputSchema": map[string]any{"type": "object"}}}}})
		case "tools/call":
			// A server-initiated request that happens to carry the same id.
			enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": "sampling/createMessage", "params": map[string]any{}})
			enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "real-result"}}}})
		}
	}
}

func TestServerRequestIDDoesNotCompleteCall(t *testing.T) {
	cReader, sWriter := io.Pipe()
	sReader, cWriter := io.Pipe()
	go idRaceServer(sReader, sWriter)
	ctx := context.Background()
	client, err := newClientWithConn(ctx, "srv", cReader, cWriter, nil)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := client.Tools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tools[0].Call(ctx, []byte(`{}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Flatten() != "real-result" {
		t.Fatalf("server request frame completed the call with the wrong result: %q", res.Flatten())
	}
}
