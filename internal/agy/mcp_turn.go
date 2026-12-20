package agy

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"time"
)

type mcpTurn struct {
	usage         mcpTurnUsage
	pending       atomic.Bool
	identities    map[string]toolIdentity
	directives    string
	sessionID     atomic.Pointer[string]
	authID        string
	resultTimeout string
	ctx           context.Context
	cancel        context.CancelFunc
	scope         string
	home          string
	bridge        *mcpBridge
	text          chan string
	done          chan struct{}
	result        agyResult
	err           error
}

func mcpScope(req Request, cfg Config, opts agyOptions) string {
	client := sha256.Sum256([]byte(req.Headers.Get("Authorization") + "\x00" + req.Headers.Get("X-Api-Key")))
	return fmt.Sprintf("%s\x00%s\x00%x", convScope(cfg, opts), req.AuthID, client)
}

type mcpResultPart struct {
	Type, Text string
	ImageURL   string `json:"image_url"`
	FileData   string `json:"file_data"`
	FileURL    string `json:"file_url"`
	Filename   string
}

func mcpResultParts(raw json.RawMessage) ([]mcpResultPart, error) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return []mcpResultPart{{Type: "text", Text: text}}, nil
	}
	var parts []mcpResultPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, NewError(CodeRequestScoped, "MCP tool result must be text or Responses content parts", 400)
	}
	for _, p := range parts {
		switch p.Type {
		case "text", "input_text", "output_text":
		case "input_image":
			if p.ImageURL == "" {
				return nil, NewError(CodeRequestScoped, "MCP tool result image_url requires a URL", 400)
			}
		case "input_file":
			if p.FileData == "" && p.FileURL == "" {
				return nil, inputError("tool result file requires file_data or file_url")
			}
		default:
			return nil, NewError(CodeRequestScoped, "unsupported MCP tool result block: "+p.Type, 400)
		}
	}
	return parts, nil
}

// agy 1.6.1 drops inline image pixels above ~10 KB raw bytes in MCP tools/call
// responses (verified between 9,872 B and 10,928 B), while keeping full-resolution
// images passed as session/prompt image blocks (.user_uploaded/).
const maxMCPToolImageRawBytes = 9500

func mcpResultsHaveOversizedImage(results []chatMessage) bool {
	for _, msg := range results {
		parts, err := mcpResultParts(msg.Content)
		if err != nil {
			return false
		}
		for _, p := range parts {
			if p.Type != "input_image" {
				continue
			}
			ref := strings.TrimSpace(p.ImageURL)
			switch {
			case strings.HasPrefix(ref, "data:"):
				comma := strings.IndexByte(ref, ',')
				if comma < 0 || !strings.Contains(ref[:comma], ";base64") {
					continue
				}
				raw, err := base64.StdEncoding.DecodeString(ref[comma+1:])
				if err != nil {
					continue
				}
				if len(raw) > maxMCPToolImageRawBytes {
					return true
				}
			case strings.HasPrefix(ref, "http://"), strings.HasPrefix(ref, "https://"):
				// Promote remote image URLs so ensureFull fetches them once for session/prompt.
				return true
			}
		}
	}
	return false
}

func nativeToolContent(raw json.RawMessage) ([]map[string]any, error) {
	parts, err := mcpResultParts(raw)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "text", "input_text", "output_text":
			out = append(out, map[string]any{"type": "text", "text": p.Text})
		case "input_image":
			content, err := acpImageBlock(p.ImageURL)
			if err != nil {
				return nil, err
			}
			out = append(out, map[string]any(content))
		case "input_file":
			data, mime, err := decodeMediaRef(nonEmpty(p.FileData, p.FileURL), mimeFromName(p.Filename))
			if err != nil {
				return nil, inputError("invalid tool result file: " + err.Error())
			}
			if len(data) == 0 || len(data) > acpMediaMaxBytes {
				return nil, inputError("invalid tool result file size")
			}
			out = append(out, map[string]any{"type": "resource", "resource": map[string]any{
				"uri": fmt.Sprintf("urn:sha256:%x", sha256.Sum256(data)), "mimeType": mime, "blob": base64.StdEncoding.EncodeToString(data),
			}})
		}
	}
	return out, nil
}

func (t *mcpTurn) next(ctx context.Context, trace *mcpTrace, messages []chatMessage, required bool, onText func(string) error) (agyResult, error) {
	var segment strings.Builder
	for {
		select {
		case chunk := <-t.text:
			segment.WriteString(chunk)
			if onText != nil {
				if err := onText(chunk); err != nil {
					t.cancel()
					return agyResult{}, err
				}
			}
		case call := <-t.bridge.calls:
			trace.offered = t.bridge.catalog.limit > 1
			if call.wrapped && len(call.calls) > 1 {
				trace.batchSize = len(call.calls)
			}
			trace.arrived = time.Now()
			calls, _ := json.Marshal(call.calls)
			text, _ := json.Marshal(segment.String())
			assistant := chatMessage{Role: "assistant", Content: text, ToolCalls: calls}
			if segment.Len() > 0 {
				assistant.Phase = "commentary"
			}
			history := append(messages[:len(messages):len(messages)], assistant)
			usage := t.usage.atCall(ctx, call.step)
			unknown := t.usage.unknownReasoning || t.usage.state == usagePending && usage.TotalTokens == 0
			trace.state = t.usage.state
			trace.denied = t.bridge.denied.Swap(0)
			t.pending.Store(trace.state == usagePending)
			if err := ctx.Err(); err != nil {
				t.cancel()
				return agyResult{}, err
			}
			if err := mcpTurns.park(t, call, convKey("", nil, history)); err != nil {
				t.cancel()
				return agyResult{}, err
			}
			return agyResult{
				ConversationID: *t.sessionID.Load(), Response: segment.String(),
				nativeMCP: true, identities: t.identities, toolCalls: call.calls,
				trace: trace, Usage: usage, unknownReasoning: unknown,
			}, nil
		case <-t.done:
			trace.arrived = time.Now()
			result := t.result
			t.usage.finish(&result)
			trace.state = t.usage.state
			trace.denied = t.bridge.denied.Swap(0)
			result.trace = trace
			if trace.state == usagePending && t.err == nil {
				log.Printf("cpa-agy-relay: MCP final response has no confirmed new usage")
			}
			result.Response = segment.String()
			result.nativeMCP = true
			if t.err == nil && required && !result.incomplete {
				return agyResult{}, NewError(CodeRequestScoped, "agy completed without the required MCP tool call", 502)
			}
			return result, t.err
		case <-ctx.Done():
			t.cancel()
			return agyResult{}, ctx.Err()
		}
	}
}

// routeMCP decides the transport before either path can emit output or start a turn.
func (p *acpPlan) routeMCP(req Request) error {
	chat := &p.chatReq
	results, err := mcpContinuation(chat.Messages)
	if err != nil {
		return err
	}
	resume := len(results) > 0
	if !resume && len(chat.Tools) == 0 && !(chat.ToolChoice == "none" && len(chat.identities) > 0) {
		return nil
	}
	suppliedTools := chat.Tools != nil
	catalog, err := planMCPCatalog(chat, p.cfg.MCPBatch)
	if err != nil {
		return err
	}
	p.nativeCatalog = &catalog
	if !resume {
		return nil
	}

	scope := mcpScope(req, p.cfg, p.opts)
	id := results[0].ToolCallID
	w, err := mcpTurns.peek(id, scope)
	if err != nil {
		return err
	}
	if p.opts.ConversationID != "" && p.opts.ConversationID != *w.turn.sessionID.Load() {
		return NewError(CodeRequestScoped, "MCP call belongs to a different conversation", 409)
	}
	ordered, err := w.orderedResults(results)
	if err != nil {
		return err
	}
	last := len(chat.Messages) - len(results) - 1
	if last >= 0 && (chat.Messages[last].Role != "assistant" || convKey("", nil, chat.Messages[:last+1]) != w.history) {
		return NewError(CodeRequestScoped, "MCP result does not match the original assistant calls and history", 409)
	}
	changed := chat.cacheScope() != w.turn.directives
	if suppliedTools && (!reflect.DeepEqual(catalog, w.turn.bridge.catalog) || !reflect.DeepEqual(chat.identities, w.turn.identities)) {
		changed = true
	}
	if chat.ToolChoice == "none" && len(w.turn.bridge.catalog.tools) > 0 {
		changed = true
	}
	oversizedImage := !changed && mcpResultsHaveOversizedImage(ordered)
	if !changed && !oversizedImage {
		p.resumeNative = ordered
		return nil
	}
	if last < 1 {
		if oversizedImage {
			return NewError(CodeRequestScoped, "an oversized MCP tool image requires the original input and assistant call", 409)
		}
		return NewError(CodeRequestScoped, "a changed MCP catalog requires the original input and assistant call", 409)
	}
	// Preflight the entire replay before consuming any pending child.
	p.opts.ConversationID = ""
	if _, err := p.ensureFull(); err != nil {
		return err
	}
	if _, err := mcpTurns.claim(id, scope); err != nil {
		return err
	}
	if oversizedImage {
		log.Printf("cpa-agy-relay: promoting oversized MCP tool image to session/prompt replay")
	}
	w.turn.cancel()
	<-w.turn.done
	return nil
}

func (p *acpPlan) executeNativeMCP(
	ctx context.Context, req Request, onText func(string) error, onPromptStart func(),
) (agyResult, error) {
	if err := ctx.Err(); err != nil {
		return agyResult{}, err
	}
	cfg, opts, chat := p.cfg, p.opts, p.chatReq
	trace := &mcpTrace{start: req.received, planned: time.Now()}
	scope := mcpScope(req, cfg, opts)
	if len(p.resumeNative) > 0 {
		id := p.resumeNative[0].ToolCallID
		w, err := mcpTurns.peek(id, scope)
		if err != nil {
			return agyResult{}, err
		}
		content, err := w.resultContent(p.resumeNative)
		if err != nil {
			return agyResult{}, err
		}
		if ctx.Err() != nil {
			return agyResult{}, ctx.Err()
		}
		w, err = mcpTurns.claim(id, scope)
		if err != nil {
			return agyResult{}, err
		}
		if onPromptStart != nil {
			onPromptStart()
		}
		trace.resumed = time.Now()
		trace.written = &w.call.written
		w.call.answer <- content
		return w.turn.next(ctx, trace, chat.Messages, chat.requiredTool, onText)
	}
	trace.tier = p.nativeCatalog.tier
	blocks, err := p.ensureFull()
	if err != nil {
		return agyResult{}, err
	}
	paths := p.mediaRefs // The native turn owns these until its last result.
	p.mediaRefs = nil
	// The upstream turn outlives the first HTTP response while Codex executes a tool.
	life, cancel := context.WithTimeout(context.Background(), requestTimeout(cfg))
	t := &mcpTurn{
		identities: chat.identities, directives: chat.cacheScope(),
		authID: req.AuthID, home: cfg.AccountHome, scope: scope,
		resultTimeout: cfg.MCPResultTimeout,
		ctx:           life, cancel: cancel, text: make(chan string), done: make(chan struct{}),
	}
	if err := mcpTurns.start(t); err != nil {
		cancel()
		releaseMediaRefs(paths)
		return agyResult{}, err
	}
	// Keep the HTTP stream uncommitted while model discovery can still fail.
	// Only the selected attempt publishes a bridge to next().
	ready := make(chan struct{})
	catalog := *p.nativeCatalog
	go func() {
		defer func() {
			if v := recover(); v != nil {
				t.err = fmt.Errorf("MCP session failed: %v", v)
			}
			if t.pending.Load() && (t.ctx.Err() != nil || t.err != nil) {
				log.Printf("cpa-agy-relay: MCP turn ended with unconfirmed usage")
			}
			cancel()
			releaseMediaRefs(paths)
			mcpTurns.finish(t)
			close(t.done)
		}()
		t.result, t.err = t.run(cfg, opts, blocks, catalog, ready)
		if t.bridge == nil && opts.ConversationID == "" && retryMCPSetup(t.err) && life.Err() == nil && ctx.Err() == nil {
			t.result, t.err = t.run(cfg, opts, blocks, catalog, ready)
		}
	}()
	select {
	case <-ready:
	case <-t.done:
		if t.bridge == nil {
			return agyResult{}, t.err
		}
	case <-ctx.Done():
		cancel()
		return agyResult{}, ctx.Err()
	}
	if onPromptStart != nil {
		onPromptStart()
	}
	return t.next(ctx, trace, chat.Messages, chat.requiredTool, onText)
}

const codeMCPCatalog = "agy_mcp_catalog_unavailable"

func retryMCPSetup(err error) bool {
	return isModelDiscoveryError(err) || AsError(err).Code == codeMCPCatalog
}

func (b *mcpBridge) waitForCatalog(c *acpClient, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-b.listed:
		if !c.alive() {
			return c.wrapErr(c.deadErr)
		}
		return b.ctx.Err()
	case <-b.ctx.Done():
		return b.ctx.Err()
	case <-c.dead:
		return c.wrapErr(c.deadErr)
	case <-timer.C:
		return &Error{
			Code: codeMCPCatalog, Message: "Antigravity could not load the native MCP tool catalog. Please retry.",
			HTTPStatus: http.StatusServiceUnavailable, Retryable: true, RetryAfterSeconds: 5,
		}
	}
}

func (t *mcpTurn) run(cfg Config, opts agyOptions, blocks []acpPromptBlock, catalog mcpCatalog, ready chan<- struct{}) (agyResult, error) {
	// A failed attempt may already have called tools/list. Isolate its
	// credentials, permissions and readiness signal from the next process.
	ctx, stop := context.WithCancel(t.ctx)
	defer stop()
	releaseSlot, err := acquireAGYSlot(ctx, cfg, singleProcessTurnWait)
	if err != nil {
		return agyResult{}, err
	}
	defer releaseSlot()
	if err := ctx.Err(); err != nil {
		return agyResult{}, err
	}
	if cfg.SingleProcess {
		evictResidentsAndWait("", errors.New("single_process mode switching to native MCP turn"))
	}
	bridge, err := newMCPBridge(ctx, t.cancel, catalog)
	if err != nil {
		return agyResult{}, err
	}
	defer os.RemoveAll(bridge.dir)
	c, err := startACP(ctx, cfg, "", bridge)
	if err != nil {
		return agyResult{}, err
	}
	var release func()
	defer func() {
		shutdownACPForConfig(cfg, c, errors.New("native MCP turn ended"))
		untrackTempACP(c)
		if release != nil {
			release()
		}
	}()
	if opts.ConversationID != "" && c.resumeMethod != "" {
		var cached *acpConv
		cached, release, err = claimConv("", cfg.AccountHome, opts.ConversationID)
		if err != nil {
			return agyResult{}, err
		}
		if cached != nil {
			cached.client.closeSession(cached.sessionID)
		}
	}
	info, err := c.openSession(t.ctx, bridge.dir, opts.ConversationID)
	if err != nil {
		return agyResult{}, c.modelSetupError(err)
	}
	sid := info.SessionID
	if opts.ConversationID == "" {
		_, release, err = claimConv("", cfg.AccountHome, sid)
		if err != nil {
			return agyResult{}, err
		}
	}
	err = setACPModel(t.ctx, c, info, opts)
	if err == nil {
		err = bridge.waitForCatalog(c, 20*time.Second)
	}
	// A failed poll also invalidates an otherwise plausible "model not found".
	// Preserve explicit authentication, quota and permission failures.
	if (err == nil || AsError(err).Code == errorCodeModelNotFound) && bridge.modelPollFailed(c.stderr.String()) {
		log.Printf("cpa-agy-relay: AGY model catalog poll failed during native MCP startup")
		return agyResult{}, modelDiscoveryError()
	}
	if err != nil {
		return agyResult{}, err
	}
	// From here on even a seed may reach the model. Never replay this turn.
	t.sessionID.Store(&sid)
	t.bridge = bridge
	close(ready)
	if !c.supportsTurnUsage {
		t.usage = startMCPUsage(cfg.AccountHome, sid, opts.ConversationID != "")
	}
	blocks, err = prepareACPText(t.ctx, c, sid, blocks, cfg)
	if err != nil {
		return agyResult{}, c.wrapErr(err)
	}
	sink := c.register(sid)
	defer c.unregister(sid)
	if c.supportsTurnUsage {
		t.usage.live = sink
	}
	t.bridge.active.Store(true)
	defer t.bridge.active.Store(false)
	result, err, _ := runACPTurn(t.ctx, c, sid, sink, blocks, func(text string) error {
		select {
		case t.text <- text:
			return nil
		case <-t.ctx.Done():
			return t.ctx.Err()
		}
	})
	return result, err
}
