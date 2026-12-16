package web

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"whalegate/internal/config"
	"whalegate/internal/ir"
	"whalegate/internal/upstream"
)

func TestRenderBodySubstitutes(t *testing.T) {
	req := &ir.Request{
		Model:        "doubao-seed",
		Instructions: "be nice",
		Metadata:     map[string]string{"bot_id": "bot_1"},
		Input: []ir.Item{
			{Kind: ir.KindMessage, Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartInputText, Text: "earlier"}}},
			{Kind: ir.KindMessage, Role: ir.RoleAssistant, Content: []ir.Part{{Type: ir.PartOutputText, Text: "reply"}}},
			{Kind: ir.KindMessage, Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartInputText, Text: "latest turn"}}},
		},
	}
	body, err := renderBody(
		`{"m":{{model}},"t":{{text}},"s":{{system}},"b":{{bot_id}},"c":{{conversation}}}`, req, "conv_9")
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	var got map[string]string
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, body)
	}
	if got["m"] != "doubao-seed" {
		t.Errorf("model = %q", got["m"])
	}
	// Only the LATEST user turn is sent: the platform keeps its own history.
	if got["t"] != "latest turn" {
		t.Errorf("text = %q", got["t"])
	}
	if got["s"] != "be nice" {
		t.Errorf("system = %q", got["s"])
	}
	if got["b"] != "bot_1" || got["c"] != "conv_9" {
		t.Errorf("bot/conv = %q/%q", got["b"], got["c"])
	}
}

// TestRenderBodyEscapesQuotes is the injection guard: a prompt containing a quote,
// a newline or a backslash must not be able to break the JSON skeleton. This is the
// reason placeholders are complete JSON values rather than text spliced into a
// string literal.
func TestRenderBodyEscapesQuotes(t *testing.T) {
	nasty := "he said \"hi\"\nand left \\ ; then }{"
	req := &ir.Request{
		Input: []ir.Item{{Kind: ir.KindMessage, Role: ir.RoleUser,
			Content: []ir.Part{{Type: ir.PartInputText, Text: nasty}}}},
	}
	body, err := renderBody(`{"t":{{text}}}`, req, "")
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !json.Valid(body) {
		t.Fatalf("body is not valid JSON: %s", body)
	}
	var got struct{ T string }
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.T != nasty {
		t.Fatalf("text mangled: %q", got.T)
	}
}

// TestOptionalPlaceholderRendersNull covers {{name?}}: an absent optional value
// becomes JSON null so the skeleton stays valid.
func TestOptionalPlaceholderRendersNull(t *testing.T) {
	req := &ir.Request{Input: []ir.Item{{Kind: ir.KindMessage, Role: ir.RoleUser,
		Content: []ir.Part{{Type: ir.PartInputText, Text: "x"}}}}}
	body, err := renderBody(`{"b":{{bot_id?}},"t":{{text}}}`, req, "")
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(string(body), `"b":null`) {
		t.Fatalf("body = %s", body)
	}
}

// TestRequiredPlaceholderFails keeps a typo from silently becoming an empty string:
// a required hole with no value is an error, not "send nothing".
func TestRequiredPlaceholderFails(t *testing.T) {
	req := &ir.Request{Input: []ir.Item{{Kind: ir.KindMessage, Role: ir.RoleUser,
		Content: []ir.Part{{Type: ir.PartInputText, Text: "x"}}}}}
	if _, err := renderBody(`{"b":{{bot_id}},"t":{{text}}}`, req, ""); err == nil {
		t.Fatalf("expected an error for a required placeholder with no value")
	}
	if _, err := renderBody(`{"a":"{{nobody_home}}"}`, req, ""); err == nil {
		t.Fatalf("expected an error for an unknown placeholder")
	}
	if _, err := renderBody(`{"a":{{text}}`, req, ""); err == nil {
		t.Fatalf("expected an error for an unterminated placeholder")
	}
}

func TestLookupPaths(t *testing.T) {
	doc := map[string]any{
		"data": map[string]any{
			"items": []any{
				map[string]any{"text": "one"},
				map[string]any{"text": "two"},
			},
		},
	}
	if got := collectText(doc, "data.items.1.text"); got != "two" {
		t.Fatalf("got %q", got)
	}
	if got := collectText(doc, "data.items"); got != "onetwo" {
		t.Fatalf("array walk got %q", got)
	}
	if got := lookupString(doc, "data.missing.deep"); got != "" {
		t.Fatalf("missing path returned %q", got)
	}
}

// TestStreamAccumulatesResentText covers the platform that resends the whole answer
// each frame: only the new suffix must be forwarded.
func TestStreamAccumulatesResentText(t *testing.T) {
	recipe := Recipe{
		Stream:   true,
		Response: ResponseMap{TextPath: "text", DoneMarker: "[DONE]"},
	}
	frames := strings.Join([]string{
		`data: {"text":"Hel"}`,
		"",
		`data: {"text":"Hello"}`,
		"",
		`data: {"text":"Hello world"}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")

	sr := newStreamReader(strings.NewReader(frames), recipe)
	var text strings.Builder
	opened := false
	for {
		ev, err := sr.Next()
		if err != nil {
			break
		}
		if ev.Type == ir.EventItemAdded {
			opened = true
		}
		if ev.Type == ir.EventTextDelta {
			text.WriteString(ev.Delta)
		}
	}
	if !opened {
		t.Fatalf("no item was opened")
	}
	if text.String() != "Hello world" {
		t.Fatalf("text = %q, want %q", text.String(), "Hello world")
	}
}

// TestStreamInBandError is the important failure mode: these platforms answer 200
// with an error body, which must not look like an empty successful answer.
func TestStreamInBandError(t *testing.T) {
	recipe := Recipe{
		Stream:   true,
		Response: ResponseMap{TextPath: "text", ErrorPath: "error.message"},
	}
	sr := newStreamReader(strings.NewReader(`data: {"error":{"message":"session expired"}}`+"\n"), recipe)
	ev, err := sr.Next()
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if ev.Type != ir.EventFailed {
		t.Fatalf("type = %q, want failed", ev.Type)
	}
	if !strings.Contains(ev.Error, "session expired") {
		t.Fatalf("error = %q", ev.Error)
	}
}

func TestStreamBareTextFragments(t *testing.T) {
	recipe := Recipe{Stream: true, Response: ResponseMap{}}
	sr := newStreamReader(strings.NewReader("data: Hel\ndata: lo\n"), recipe)
	var text strings.Builder
	for {
		ev, err := sr.Next()
		if err != nil {
			break
		}
		if ev.Type == ir.EventTextDelta {
			text.WriteString(ev.Delta)
		}
	}
	if text.String() != "Hello" {
		t.Fatalf("text = %q", text.String())
	}
}

func TestDecodeJSONResponse(t *testing.T) {
	recipe := Recipe{
		Response: ResponseMap{
			TextPath:             "data.answer",
			UsagePath:            "usage",
			PromptTokensPath:     "prompt",
			CompletionTokensPath: "completion",
		},
	}
	items, usage, finish, err := decodeJSONResponse(
		[]byte(`{"data":{"answer":"hi there"},"usage":{"prompt":5,"completion":7}}`), recipe)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(items) != 1 || items[0].Content[0].Text != "hi there" {
		t.Fatalf("items = %+v", items)
	}
	if usage == nil || usage.InputTokens != 5 || usage.OutputTokens != 7 {
		t.Fatalf("usage = %+v", usage)
	}
	if finish != ir.FinishStop {
		t.Fatalf("finish = %q", finish)
	}
}

func TestDecodeJSONErrorBody(t *testing.T) {
	recipe := Recipe{Response: ResponseMap{TextPath: "text", ErrorPath: "msg"}}
	if _, _, _, err := decodeJSONResponse([]byte(`{"msg":"quota exceeded"}`), recipe); err == nil {
		t.Fatalf("expected an error for an in-band error body")
	}
}

// TestConversationKeyUsesPreviousResponseId pins the locking identity: the CLIENT
// owns the thread, so its previous_response_id is the lock key.
func TestConversationKeyUsesPreviousResponseId(t *testing.T) {
	if got := conversationKey(&ir.Request{PreviousResponseID: "resp_abc"}); got != "resp_abc" {
		t.Fatalf("key = %q", got)
	}
	req := &ir.Request{Metadata: map[string]string{"conversation_id": "conv_1"}}
	if got := conversationKey(req); got != "conv_1" {
		t.Fatalf("key = %q", got)
	}
	if got := conversationKey(&ir.Request{}); got != "" {
		t.Fatalf("an independent turn needs no lock, got %q", got)
	}
}

// TestKnownRecipesRenderable proves every built-in recipe is either usable or
// explicitly marked unusable.
//
// The rule is deliberately two-sided. A recipe that claims to work must have a
// login target, a cookie domain and a body that actually renders — a shipped
// recipe that cannot render is a broken platform, and this catches it before a
// user does. A recipe that is marked Unimplemented (or served by a native
// adapter via Dedicated) must NOT carry a chat path or a body: keeping a
// plausible-looking path on a platform whose real protocol is elsewhere is how a
// reader mistakes a guess for an integration. It must still name a login URL and
// a cookie domain, because capturing the login is the one thing such a recipe
// legitimately does.
func TestKnownRecipesRenderable(t *testing.T) {
	req := &ir.Request{
		Model: "m",
		Input: []ir.Item{{Kind: ir.KindMessage, Role: ir.RoleUser,
			Content: []ir.Part{{Type: ir.PartInputText, Text: "hi"}}}},
	}
	for _, name := range KnownNames() {
		r, _ := Known(name)
		if r.LoginURL == "" || len(r.CookieDomains) == 0 {
			t.Fatalf("recipe %s is incomplete: %+v", name, r)
		}
		if r.Unimplemented != "" || r.Dedicated != "" {
			if r.ChatPath != "" || r.Body != "" {
				t.Fatalf("recipe %s is not run by the recipe engine but still carries a chat path/body: %+v", name, r)
			}
			continue
		}
		if r.ChatPath == "" || r.Body == "" {
			t.Fatalf("recipe %s has no chat path or body and is not marked unimplemented: %+v", name, r)
		}
		if _, err := renderBody(r.Body, req, "conv"); err != nil {
			t.Fatalf("recipe %s body does not render: %v", name, err)
		}
	}
}

// TestEveryRecipeIsAWebSession pins the link between the recipe registry and the
// config package's idea of a web platform.
//
// These two lists used to be maintained by hand — the registry in this package
// and a hardcoded `Type == "doubao_web" || Type == "workbuddy"` in config — and a
// platform omitted from the config side did not merely lose a label: config
// demanded a base_url it did not have, refused it a vault, and the console's
// login handler rejected it as "not a web platform". Registering from init makes
// that drift impossible, and this test fails loudly if the registration is ever
// dropped.
func TestEveryRecipeIsAWebSession(t *testing.T) {
	for _, name := range KnownNames() {
		p := &config.Platform{Name: name, Type: name}
		if !p.IsWebSession() {
			t.Fatalf("recipe %q is registered but config does not treat type %q as a web session", name, name)
		}
	}
	// A type with no recipe must not be treated as one: config would then skip
	// the base_url requirement and open a vault for a platform that has no way to
	// use either.
	if (&config.Platform{Name: "x", Type: "no_such_recipe_type"}).IsWebSession() {
		t.Fatal("an unknown type must not be treated as a web session")
	}
}

// A waiter that has already looked up the entry must keep it alive: deleting on
// the first release lets a third caller create a second mutex for the same
// conversation and run concurrently with the waiter.
func TestConversationLockSerializesWaiter(t *testing.T) {
	locks := newConversationLocks()
	unlockA := locks.lock("conv")

	bAcquired := make(chan struct{})
	releaseB := make(chan struct{})
	doneB := make(chan struct{})
	go func() {
		defer close(doneB)
		unlock := locks.lock("conv")
		close(bAcquired)
		<-releaseB
		unlock()
	}()

	// Wait until B has joined the entry (refs == 2); it is then blocked on the
	// mutex itself, which is exactly the state the old release forgot about.
	for {
		locks.mu.Lock()
		entry := locks.locks["conv"]
		refs := 0
		if entry != nil {
			refs = entry.refs
		}
		locks.mu.Unlock()
		if refs == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	unlockA()
	select {
	case <-bAcquired:
	case <-time.After(time.Second):
		t.Fatal("B never acquired the conversation lock")
	}

	cAcquired := make(chan struct{})
	doneC := make(chan struct{})
	go func() {
		defer close(doneC)
		unlock := locks.lock("conv")
		close(cAcquired)
		unlock()
	}()
	select {
	case <-cAcquired:
		t.Fatal("C acquired while B still held the conversation lock")
	case <-time.After(30 * time.Millisecond):
	}

	close(releaseB)
	select {
	case <-cAcquired:
	case <-time.After(time.Second):
		t.Fatal("C never acquired after B released")
	}
	<-doneB
	<-doneC
}

// Complete must refuse an Unimplemented recipe with the recipe's explanation,
// not fail later on an empty body template.
func TestCompleteRefusesUnimplementedRecipe(t *testing.T) {
	a := &Adapter{Platform: "workbuddy", Recipe: Recipe{Unimplemented: "ACP required"}}
	_, err := a.Complete(context.Background(), &ir.Request{}, upstream.Credential{})
	if err == nil || !strings.Contains(err.Error(), "not usable yet") {
		t.Fatalf("Complete = %v, want 'not usable yet'", err)
	}
	var unimplemented *UnimplementedError
	if !errors.As(err, &unimplemented) {
		t.Fatalf("Complete error = %T, want *UnimplementedError", err)
	}
	if unimplemented.Platform != "workbuddy" || unimplemented.Detail != "ACP required" {
		t.Fatalf("UnimplementedError = %+v", unimplemented)
	}
}
