package workbuddy

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"

	"whalegate/internal/ir"
	"whalegate/internal/session"
	"whalegate/internal/upstream"
)

// acpInvocation is the state of one in-flight WorkBuddy turn.
type acpInvocation struct {
	ctx     context.Context
	adapter *Adapter
	cookies string
	sess    *session.Session

	link    string // ACP endpoint returned by the conversation
	token   string
	session string
	cwd     string
	model   string

	connID string
	emit   func(*ir.Event) error

	res *upstream.Result

	text       strings.Builder
	reasoning  strings.Builder
	textOpen   bool
	reasonOpen bool
	textIndex  int

	usage  *ir.Usage
	finish string
	done   bool
	err    error
}

// rpcMessage is one JSON-RPC 2.0 envelope carried by an SSE frame.
type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (e *rpcError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("json-rpc %d: %s", e.Code, e.Message)
}

// bootstrap POSTs the JSON-RPC batch that opens the connection and starts the
// prompt, then consumes the SSE reply until the prompt response arrives.
func (inv *acpInvocation) bootstrap(ctx context.Context, prompt string) error {
	inv.ctx = ctx
	initParams := map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs": map[string]any{"readTextFile": false, "writeTextFile": false},
		},
	}
	batch := map[string]any{
		"initialize": map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": initParams,
		},
		"sessionNew": map[string]any{
			"jsonrpc": "2.0", "id": 2, "method": "session/new",
			"params": map[string]any{"sessionId": inv.session, "cwd": inv.cwd, "mcpServers": []any{}},
		},
	}
	if inv.model != "" {
		batch["setModel"] = map[string]any{
			"jsonrpc": "2.0", "id": 3, "method": "session/set_model",
			"params": map[string]any{"sessionId": inv.session, "modelId": inv.model},
		}
	}
	batch["prompt"] = map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "session/prompt",
		"params": map[string]any{
			"sessionId": inv.session,
			"prompt":    []map[string]any{{"type": "text", "text": prompt}},
			"_meta": map[string]any{
				"codebuddy.ai": map[string]any{"clientRequestId": newRequestID()},
			},
		},
	}
	payload, err := json.Marshal(batch)
	if err != nil {
		return err
	}
	status, header, body, err := inv.adapter.doStream(ctx, "POST", inv.link+"/bootstrap", inv.acpHeaders(""), payload)
	if err != nil {
		return err
	}
	if status != 200 {
		data := upstream.ReadErrorBody(body)
		body.Close()
		return fmt.Errorf("workbuddy: bootstrap returned %d: %s", status, bootstrapError(data))
	}
	inv.connID = strings.TrimSpace(header.Get("Acp-Connection-Id"))
	if inv.connID == "" {
		body.Close()
		return errors.New("workbuddy: bootstrap did not return Acp-Connection-Id")
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(header.Get("content-type"), ";")[0]))
	defer body.Close()
	if contentType == "application/json" {
		data, err := upstream.ReadLimited(body, upstream.MaxResponseBody)
		if err != nil {
			return err
		}
		if err := inv.handlePayload(data); err != nil {
			return err
		}
		return inv.err
	}
	if contentType != "" && contentType != "text/event-stream" {
		return fmt.Errorf("workbuddy: bootstrap returned unexpected content-type %q", contentType)
	}
	if err := inv.readSSE(ctx, body); err != nil {
		return err
	}
	return inv.err
}

// bootstrapError extracts the human message of a 400 reply.
func bootstrapError(data []byte) string {
	var doc struct {
		Error any `json:"error"`
	}
	if json.Unmarshal(data, &doc) == nil && doc.Error != nil {
		switch v := doc.Error.(type) {
		case string:
			return v
		case map[string]any:
			if msg, ok := v["message"].(string); ok {
				return msg
			}
		}
	}
	return string(upstream.ReadErrorBody(strings.NewReader(string(data))))
}

// readSSE consumes an SSE stream and dispatches each JSON-RPC frame.
func (inv *acpInvocation) readSSE(ctx context.Context, r io.Reader) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var data strings.Builder
	hasData := false
	flush := func() error {
		if !hasData {
			return nil
		}
		payload := data.String()
		data.Reset()
		hasData = false
		return inv.handlePayload([]byte(payload))
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			line = strings.TrimRight(line, "\r\n")
			switch {
			case line == "":
				if ferr := flush(); ferr != nil {
					return ferr
				}
				if inv.done {
					return nil
				}
			case strings.HasPrefix(line, ":"):
				// Heartbeat/comment.
			case strings.HasPrefix(line, "data:"):
				v := strings.TrimPrefix(line, "data:")
				v = strings.TrimPrefix(v, " ")
				if hasData {
					data.WriteByte('\n')
				}
				data.WriteString(v)
				hasData = true
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if ferr := flush(); ferr != nil {
					return ferr
				}
				return nil
			}
			return err
		}
	}
}

// handlePayload parses one SSE data payload as JSON. Non-JSON frames are
// ignored: ACP only carries JSON-RPC here.
func (inv *acpInvocation) handlePayload(payload []byte) error {
	var msg rpcMessage
	if err := json.Unmarshal(payload, &msg); err != nil {
		return nil
	}
	if msg.Method != "" {
		switch msg.Method {
		case "session/update":
			inv.applyUpdate(msg.Params)
		case "session/request_permission":
			inv.replyPermission(inv.ctxOrBackground(), msg.ID, msg.Params)
		default:
			if len(msg.ID) > 0 && string(msg.ID) != "null" {
				inv.replyUnsupported(inv.ctxOrBackground(), msg.ID)
			}
		}
		return nil
	}
	if len(msg.ID) == 0 {
		return nil
	}
	id := strings.Trim(string(msg.ID), `"`)
	switch id {
	case "1", "2":
		if msg.Error != nil {
			inv.err = msg.Error
			inv.done = true
		}
	case "3":
		// A model the workspace does not offer must not abort the turn: the
		// prompt still runs with the account's default model.
	case "4":
		inv.done = true
		if msg.Error != nil {
			inv.err = msg.Error
			return nil
		}
		var result struct {
			StopReason string `json:"stopReason"`
		}
		_ = json.Unmarshal(msg.Result, &result)
		inv.finish = finishFromStop(result.StopReason)
	}
	return nil
}

// ctxOrBackground keeps control replies tied to the turn's lifetime but never
// requires callers to carry a nil context.
func (inv *acpInvocation) ctxOrBackground() context.Context {
	if inv.ctx != nil {
		return inv.ctx
	}
	return context.Background()
}

// applyUpdate maps a session/update notification onto IR events.
func (inv *acpInvocation) applyUpdate(params json.RawMessage) {
	var p struct {
		Update json.RawMessage `json:"update"`
	}
	if err := json.Unmarshal(params, &p); err != nil || len(p.Update) == 0 {
		return
	}
	var u struct {
		SessionUpdate string          `json:"sessionUpdate"`
		Content       json.RawMessage `json:"content"`
		Used          int             `json:"used"`
		Size          int             `json:"size"`
		Meta          struct {
			Usage struct {
				CompletionTokens int `json:"completion_tokens"`
				OutputTokens     int `json:"output_tokens"`
				OutputTokensAlt  int `json:"outputTokens"`
				PromptTokens     int `json:"prompt_tokens"`
				CachedTokens     int `json:"prompt_cache_hit_tokens"`
				CachedTokensAlt  int `json:"cache_read_input_tokens"`
			} `json:"usage"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(p.Update, &u); err != nil {
		return
	}
	switch u.SessionUpdate {
	case "agent_message_chunk", "assistant_message_chunk":
		if text := contentText(u.Content); text != "" {
			_ = inv.emitText(text)
		}
	case "agent_thought_chunk":
		if text := contentText(u.Content); text != "" {
			_ = inv.emitReasoning(text)
		}
	case "usage_update":
		out := firstPositive(
			u.Meta.Usage.CompletionTokens,
			u.Meta.Usage.OutputTokens,
			u.Meta.Usage.OutputTokensAlt,
		)
		in := u.Used
		if in == 0 {
			in = u.Meta.Usage.PromptTokens
		}
		inv.usage = &ir.Usage{
			InputTokens:  in,
			OutputTokens: out,
			CachedTokens: firstPositive(u.Meta.Usage.CachedTokens, u.Meta.Usage.CachedTokensAlt),
		}
	}
}

// emitText opens the assistant message on the first chunk, then streams deltas.
func (inv *acpInvocation) emitText(delta string) error {
	inv.text.WriteString(delta)
	if inv.emit == nil {
		return nil
	}
	if !inv.textOpen {
		inv.textOpen = true
		if inv.reasonOpen {
			inv.textIndex = 1
		}
		item := &ir.Item{Kind: ir.KindMessage, ID: "message_0", Role: ir.RoleAssistant}
		if err := inv.emit(&ir.Event{
			Type: ir.EventItemAdded, ItemID: item.ID, Index: inv.textIndex, Item: item,
		}); err != nil {
			return err
		}
	}
	return inv.emit(&ir.Event{Type: ir.EventTextDelta, ItemID: "message_0", Delta: delta})
}

// emitReasoning streams a thinking chunk as a reasoning item.
func (inv *acpInvocation) emitReasoning(delta string) error {
	inv.reasoning.WriteString(delta)
	if inv.emit == nil {
		return nil
	}
	if !inv.reasonOpen {
		inv.reasonOpen = true
		item := &ir.Item{Kind: ir.KindReasoning, ID: "reasoning_0"}
		if err := inv.emit(&ir.Event{
			Type: ir.EventItemAdded, ItemID: item.ID, Index: 0, Item: item,
		}); err != nil {
			return err
		}
	}
	return inv.emit(&ir.Event{Type: ir.EventReasoningDelta, ItemID: "reasoning_0", Delta: delta})
}

// finishResult materialises the accumulated turn for the caller.
func (inv *acpInvocation) finishResult() {
	if inv.reasoning.Len() > 0 {
		inv.res.Items = append(inv.res.Items, ir.Item{
			Kind: ir.KindReasoning, ID: "reasoning_0",
			Summary: []ir.Part{{Type: ir.PartSummaryText, Text: inv.reasoning.String()}},
		})
	}
	if inv.text.Len() > 0 {
		inv.res.Items = append(inv.res.Items, ir.Item{
			Kind: ir.KindMessage, ID: "message_0", Role: ir.RoleAssistant,
			Content: []ir.Part{{Type: ir.PartOutputText, Text: inv.text.String()}},
		})
	}
	if inv.usage != nil {
		inv.res.Usage = inv.usage
	}
	if inv.finish == "" {
		inv.finish = ir.FinishStop
	}
	inv.res.Finish = inv.finish
}

// acpHeaders builds the headers of an ACP request. Cookies are only replayed
// when the ACP endpoint is on the same host as the web app; the bearer token is
// the ACP credential and must not be accompanied by cookies sent cross-origin.
func (inv *acpInvocation) acpHeaders(connID string) map[string]string {
	h := map[string]string{
		"Accept":        "text/event-stream, application/json",
		"Content-Type":  "application/json",
		"Authorization": "Bearer " + inv.token,
		"X-Request-ID":  newRequestID(),
	}
	if connID != "" {
		h["Acp-Connection-Id"] = connID
	}
	for k, v := range inv.adapter.staticHeaders() {
		h[k] = v
	}
	ua := defaultUserAgent
	if inv.sess != nil && inv.sess.UserAgent != "" {
		ua = inv.sess.UserAgent
	}
	h["User-Agent"] = ua
	if inv.cookies != "" && sameHost(inv.link, inv.adapter.base()) {
		h["Cookie"] = inv.cookies
	}
	return h
}

// replyPermission answers a server permission request. The proxy approves the
// narrowest allow option because WorkBuddy's tools run in its own remote
// workspace; rejecting every tool would make the agent unusable.
func (inv *acpInvocation) replyPermission(ctx context.Context, id, params json.RawMessage) {
	var p struct {
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	_ = json.Unmarshal(params, &p)
	option := ""
	for _, o := range p.Options {
		if o.Kind == "allow_once" {
			option = o.OptionID
			break
		}
	}
	if option == "" {
		for _, o := range p.Options {
			if o.Kind == "allow_always" {
				option = o.OptionID
				break
			}
		}
	}
	if option == "" && len(p.Options) > 0 {
		option = p.Options[0].OptionID
	}
	var outcome map[string]any
	if option == "" {
		outcome = map[string]any{"outcome": "cancelled"}
	} else {
		outcome = map[string]any{"outcome": "selected", "optionId": option}
	}
	inv.postControl(ctx, map[string]any{
		"jsonrpc": "2.0", "id": json.RawMessage(id), "result": map[string]any{"outcome": outcome},
	})
}

// replyUnsupported answers a server request this proxy does not implement, so
// the agent does not wait for a reply that will never come.
func (inv *acpInvocation) replyUnsupported(ctx context.Context, id json.RawMessage) {
	inv.postControl(ctx, map[string]any{
		"jsonrpc": "2.0", "id": json.RawMessage(id),
		"error": map[string]any{"code": -32601, "message": "method not supported by the whalegate proxy"},
	})
}

// postControl sends a JSON-RPC response over the ACP endpoint. Delivery is best
// effort: a failed control reply must not discard text already streamed.
func (inv *acpInvocation) postControl(ctx context.Context, msg any) {
	payload, err := json.Marshal(msg)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	status, _, body, err := inv.adapter.doStream(ctx, "POST", inv.link, inv.acpHeaders(inv.connID), payload)
	if err != nil {
		return
	}
	body.Close()
	_ = status
}

// doStream is the streaming counterpart of doJSON.
func (a *Adapter) doStream(ctx context.Context, method, rawURL string, headers map[string]string, body []byte) (int, fhttp.Header, io.ReadCloser, error) {
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	req, err := fhttp.NewRequestWithContext(ctx, method, rawURL, rdr)
	if err != nil {
		return 0, nil, nil, &upstream.UpstreamError{Err: err}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := a.Doer.Do(req)
	if err != nil {
		return 0, nil, nil, &upstream.UpstreamError{Err: err}
	}
	return resp.StatusCode, resp.Header, resp.Body, nil
}

// contentText extracts text from an ACP content value. The field may be a bare
// string, {text}, {content:{text}}, or an array of text parts.
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Content *struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if obj.Text != "" {
			return obj.Text
		}
		if obj.Content != nil {
			return obj.Content.Text
		}
	}
	var arr []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &arr) == nil {
		var b strings.Builder
		for _, p := range arr {
			if p.Text != "" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return ""
}

// finishFromStop maps ACP stopReason onto IR vocabulary.
func finishFromStop(reason string) string {
	switch strings.ToLower(reason) {
	case "max_tokens", "max_output_tokens", "length":
		return ir.FinishLength
	case "refusal", "content_filter", "safety":
		return ir.FinishContent
	default:
		return ir.FinishStop
	}
}

// sameHost reports whether two absolute URLs share a host.
func sameHost(a, b string) bool {
	ua, err := url.Parse(a)
	if err != nil {
		return false
	}
	ub, err := url.Parse(b)
	if err != nil {
		return false
	}
	return strings.EqualFold(ua.Host, ub.Host)
}

func firstPositive(values ...int) int {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

// newRequestID returns the idempotency key WorkBuddy expects per prompt.
func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("wg-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
