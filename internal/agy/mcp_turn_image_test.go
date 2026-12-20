package agy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

func testPNGDataURL(n int, fill byte) (string, string) {
	b64 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{fill}, n))
	return b64, "data:image/png;base64," + b64
}

func TestMCPResultsHaveOversizedImage(t *testing.T) {
	t.Parallel()
	_, atLimit := testPNGDataURL(maxMCPToolImageRawBytes, 0x01)
	_, overLimit := testPNGDataURL(maxMCPToolImageRawBytes+1, 0x02)
	_, small := testPNGDataURL(7618, 0x03)

	cases := []struct {
		name string
		msgs []chatMessage
		want bool
	}{
		{
			name: "text_only",
			msgs: []chatMessage{{Role: "tool", Content: json.RawMessage(`"ok"`)}},
			want: false,
		},
		{
			name: "exact_limit",
			msgs: []chatMessage{{Role: "tool", Content: mustMarshalParts(t, []map[string]string{{"type": "input_image", "image_url": atLimit}})}},
			want: false,
		},
		{
			name: "one_byte_over_limit",
			msgs: []chatMessage{{Role: "tool", Content: mustMarshalParts(t, []map[string]string{{"type": "input_image", "image_url": overLimit}})}},
			want: true,
		},
		{
			name: "two_small_images_per_image_limit",
			msgs: []chatMessage{{Role: "tool", Content: mustMarshalParts(t, []map[string]string{
				{"type": "input_image", "image_url": small},
				{"type": "input_image", "image_url": small},
			})}},
			want: false,
		},
		{
			name: "https_remote_url",
			msgs: []chatMessage{{Role: "tool", Content: mustMarshalParts(t, []map[string]string{{"type": "input_image", "image_url": "https://example.com/a.png"}})}},
			want: true,
		},
		{
			name: "http_remote_url",
			msgs: []chatMessage{{Role: "tool", Content: mustMarshalParts(t, []map[string]string{{"type": "input_image", "image_url": "http://example.com/a.png"}})}},
			want: true,
		},
		{
			name: "invalid_base64_falls_through",
			msgs: []chatMessage{{Role: "tool", Content: mustMarshalParts(t, []map[string]string{{"type": "input_image", "image_url": "data:image/png;base64,!!!"}})}},
			want: false,
		},
		{
			name: "non_base64_data_url_falls_through",
			msgs: []chatMessage{{Role: "tool", Content: mustMarshalParts(t, []map[string]string{{"type": "input_image", "image_url": "data:image/png,abc"}})}},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mcpResultsHaveOversizedImage(tc.msgs); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func mustMarshalParts(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func parkImageTurn(t *testing.T) (Config, agyOptions, Request, string, turnRequest, toolcall.Call, *mcpTurn, *mcpWaiter) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.ACPToolTransport = "mcp"
	opts := agyOptions{HasTools: true, ConversationID: "existing-sid"}
	chat, cat := batchCatalog(t, batchToolSpec, "", false)
	call := toolcall.Call{
		ID:   MCPCallPrefix + mcpSecret(16),
		Type: "function",
		Function: toolcall.Function{
			Name:      "lookup",
			Arguments: `{"n":1}`,
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	req := Request{AuthID: "account", Headers: http.Header{"Authorization": {"Bearer fixture"}}}
	scope := mcpScope(req, cfg, opts)
	sid := "existing-sid"
	turn := &mcpTurn{
		authID:     req.AuthID,
		ctx:        ctx,
		cancel:     cancel,
		scope:      scope,
		bridge:     &mcpBridge{catalog: cat},
		identities: chat.identities,
		done:       make(chan struct{}),
	}
	turn.sessionID.Store(&sid)
	if err := mcpTurns.start(turn); err != nil {
		t.Fatal(err)
	}
	go func() {
		<-ctx.Done()
		mcpTurns.finish(turn)
		close(turn.done)
	}()
	t.Cleanup(func() {
		cancel()
		<-turn.done
	})
	inv := &mcpInvocation{calls: []toolcall.Call{call}, answer: make(chan []map[string]any, 1)}
	rawCalls, _ := json.Marshal([]toolcall.Call{call})
	history := append(chat.Messages[:len(chat.Messages):len(chat.Messages)], chatMessage{Role: "assistant", ToolCalls: rawCalls})
	if err := mcpTurns.park(turn, inv, convKey("", nil, history)); err != nil {
		t.Fatal(err)
	}
	w, err := mcpTurns.peek(call.ID, scope)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, opts, req, scope, chat, call, turn, w
}

func makeImageFollowup(t *testing.T, chat turnRequest, call toolcall.Call, parts []map[string]string, withHistory bool) []byte {
	t.Helper()
	var input []responseObject
	if withHistory {
		callItem, err := responseCall(call, chat.identities["lookup"])
		if err != nil {
			t.Fatal(err)
		}
		input = append(input, responseObject{"role": "user", "content": "lookup"}, callItem)
	}
	input = append(input, responseObject{"type": "function_call_output", "call_id": call.ID, "output": parts})
	b, err := json.Marshal(responseObject{"input": input, "tools": chat.Tools})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRouteMCPOversizedImage(t *testing.T) {
	_, atLimit := testPNGDataURL(maxMCPToolImageRawBytes, 0x11)
	_, small := testPNGDataURL(7618, 0x12)
	overB64, overLimit := testPNGDataURL(maxMCPToolImageRawBytes+1, 0x13)

	t.Run("exact_limit_stays_native", func(t *testing.T) {
		cfg, opts, req, scope, chat, call, turn, _ := parkImageTurn(t)
		req.Payload = makeImageFollowup(t, chat, call, []map[string]string{{"type": "input_image", "image_url": atLimit}}, true)
		plan, err := planACP(req, opts, cfg)
		if err != nil {
			t.Fatalf("planACP failed: %v", err)
		}
		defer plan.release()
		if len(plan.resumeNative) != 1 || plan.hasFull || turn.ctx.Err() != nil {
			t.Fatalf("expected native resume: resume=%d hasFull=%v cancelled=%v", len(plan.resumeNative), plan.hasFull, turn.ctx.Err())
		}
		if _, err := mcpTurns.peek(call.ID, scope); err != nil {
			t.Fatalf("waiter should remain parked: %v", err)
		}
	})

	t.Run("two_small_images_stay_native", func(t *testing.T) {
		cfg, opts, req, _, chat, call, turn, _ := parkImageTurn(t)
		req.Payload = makeImageFollowup(t, chat, call, []map[string]string{
			{"type": "input_image", "image_url": small},
			{"type": "input_image", "image_url": small},
		}, true)
		plan, err := planACP(req, opts, cfg)
		if err != nil {
			t.Fatalf("planACP failed: %v", err)
		}
		defer plan.release()
		if len(plan.resumeNative) != 1 || plan.hasFull || turn.ctx.Err() != nil {
			t.Fatalf("expected native resume for two small images: resume=%d hasFull=%v cancelled=%v", len(plan.resumeNative), plan.hasFull, turn.ctx.Err())
		}
	})

	t.Run("oversized_promotes_to_replay", func(t *testing.T) {
		cfg, opts, req, scope, chat, call, turn, _ := parkImageTurn(t)
		req.Payload = makeImageFollowup(t, chat, call, []map[string]string{
			{"type": "input_text", "text": "image ready"},
			{"type": "input_image", "image_url": overLimit},
		}, true)
		plan, err := planACP(req, opts, cfg)
		if err != nil {
			t.Fatalf("planACP failed: %v", err)
		}
		defer plan.release()
		if len(plan.resumeNative) != 0 || plan.opts.ConversationID != "" || !plan.hasFull {
			t.Fatalf("expected replay promotion: resume=%d conv=%q hasFull=%v", len(plan.resumeNative), plan.opts.ConversationID, plan.hasFull)
		}
		if turn.ctx.Err() == nil {
			t.Fatal("expected parked turn to be cancelled")
		}
		if _, err := mcpTurns.peek(call.ID, scope); err == nil {
			t.Fatal("expected waiter to be claimed on promotion")
		}
		found := false
		for _, blk := range plan.full {
			if blk["type"] == "image" && blk["data"] == overB64 {
				found = true
			}
		}
		if !found {
			t.Fatal("expected oversized image block in replay prompt")
		}
	})

	t.Run("oversized_without_history_returns_409", func(t *testing.T) {
		cfg, opts, req, scope, chat, call, turn, _ := parkImageTurn(t)
		req.Payload = makeImageFollowup(t, chat, call, []map[string]string{{"type": "input_image", "image_url": overLimit}}, false)
		_, err := planACP(req, opts, cfg)
		if mcpErrorStatus(err) != 409 || !strings.Contains(err.Error(), "oversized MCP tool image") {
			t.Fatalf("expected 409 oversized image error, got %v", err)
		}
		if turn.ctx.Err() != nil {
			t.Fatal("turn must not be cancelled when history is missing")
		}
		if _, err := mcpTurns.peek(call.ID, scope); err != nil {
			t.Fatalf("waiter should remain parked: %v", err)
		}
	})

	t.Run("remote_url_without_history_returns_409", func(t *testing.T) {
		cfg, opts, req, _, chat, call, turn, _ := parkImageTurn(t)
		req.Payload = makeImageFollowup(t, chat, call, []map[string]string{{"type": "input_image", "image_url": "https://example.com/img.png"}}, false)
		_, err := planACP(req, opts, cfg)
		if mcpErrorStatus(err) != 409 || !strings.Contains(err.Error(), "oversized MCP tool image") {
			t.Fatalf("expected 409 oversized image error for remote URL, got %v", err)
		}
		if turn.ctx.Err() != nil {
			t.Fatal("turn must not be cancelled when history is missing")
		}
	})

	t.Run("invalid_base64_stays_native_for_validation", func(t *testing.T) {
		cfg, opts, req, _, chat, call, turn, w := parkImageTurn(t)
		req.Payload = makeImageFollowup(t, chat, call, []map[string]string{{"type": "input_image", "image_url": "data:image/png;base64,!!!"}}, true)
		plan, err := planACP(req, opts, cfg)
		if err != nil {
			t.Fatalf("planACP failed: %v", err)
		}
		defer plan.release()
		if len(plan.resumeNative) != 1 || turn.ctx.Err() != nil {
			t.Fatalf("expected native fallthrough: resume=%d cancelled=%v", len(plan.resumeNative), turn.ctx.Err())
		}
		if _, err := w.resultContent(plan.resumeNative); err == nil {
			t.Fatal("expected nativeToolContent to reject invalid base64")
		}
	})
}
