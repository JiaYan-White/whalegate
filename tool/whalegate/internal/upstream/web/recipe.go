// Package web implements upstream adapters for platforms that expose no public
// API and are driven through their web front end.
//
// The design constraint that shapes this package: those endpoints are private,
// undocumented and changed without notice, so the adapter must be data-driven.
// Every URL, header and payload shape lives in a recipe, not in Go code, and a
// platform change becomes a config edit rather than a rebuild.
//
// Legality note: these platforms' terms forbid automated access to their web
// endpoints. This package therefore ships NO credentials and no login flow of its
// own — the user brings their own logged-in session, and the risk of using it
// this way is the user's. The vault is a convenience for cookies the user already
// obtained legitimately, not a way around a paid tier.
package web

import "whalegate/internal/config"

// init publishes every built-in recipe name to the config package, so that
// "is this platform a web session?" is answered by this registry instead of a
// second hand-maintained list in config. Adding a recipe below is then enough to
// make a platform of that type behave like a web session everywhere.
func init() {
	for name := range known {
		config.RegisterWebSessionType(name)
	}
}

// Recipe describes how to talk to one web platform.
//
// It is deliberately declarative. The fields below cover the shapes seen in
// practice: a JSON POST whose response is either a plain JSON body or an SSE
// stream, optional signed parameters, and cookies plus a fixed header set.
type Recipe struct {
	// ChatPath is the endpoint that accepts a conversation turn.
	ChatPath string `yaml:"chat_path"`
	// ModelsPath, when set, lets the adapter list models from the platform.
	ModelsPath string `yaml:"models_path,omitempty"`

	// Stream selects SSE handling for the response.
	Stream bool `yaml:"stream"`

	// Body is the request template. Values of the form {{model}}, {{text}},
	// {{system}}, {{conversation}} and {{bot_id}} are substituted as whole JSON
	// values (no surrounding quotes). A trailing '?' marks a placeholder optional
	// (rendered as null), e.g. {{conversation?}}; see renderBody for the exact
	// supported set, which is authoritative.
	//
	// Templates rather than Go structs because platforms disagree on
	// everything: one wants {"content":[{"type":"text","text":".."}]}, another
	// wants {"prompt":".."}, a third wants a nested conversation envelope.
	Body string `yaml:"body"`

	// Response maps the upstream JSON onto the IR. Each path is a dot-separated
	// JSON path; "0" indexes an array.
	Response ResponseMap `yaml:"response"`

	// Headers are replayed verbatim, on top of the cookie jar.
	Headers map[string]string `yaml:"headers,omitempty"`

	// RequiredCookies, when set, must all be present or the login is judged
	// stale before any request is made. This turns "401 later" into "not logged
	// in now", which is a much better error to show.
	RequiredCookies []string `yaml:"required_cookies,omitempty"`

	// LoginURL is where the login window opens for this platform.
	LoginURL string `yaml:"login_url,omitempty"`
	// CookieDomains are the domains captured at login.
	CookieDomains []string `yaml:"cookie_domains,omitempty"`
	// CheckURL is polled to decide whether the login finished.
	CheckURL string `yaml:"check_url,omitempty"`

	// UserAgent is replayed when the login did not record one.
	UserAgent string `yaml:"user_agent,omitempty"`

	// Unimplemented, when non-empty, marks a recipe whose request shape is known
	// to be wrong or unknown. The adapter refuses the turn with this text instead
	// of sending a request that would fail as a mystery 404. It exists so a
	// half-mapped platform can still be configured for its LOGIN (cookies are
	// captured and ready) without pretending its chat path works.
	Unimplemented string `yaml:"unimplemented,omitempty"`

	// Dedicated, when non-empty, names a native adapter that implements this
	// platform's chat protocol. The recipe then supplies only the login metadata
	// (URL, cookie domains, headers) and is never executed by the recipe engine;
	// a platform whose protocol is not a single JSON POST (WorkBuddy's ACP over
	// SSE) can still appear here so login capture and console status work.
	Dedicated string `yaml:"dedicated,omitempty"`
}

// ResponseMap locates the pieces of a platform's reply.
//
// Every path is optional: a platform that returns a single text field only needs
// TextPath. The adapter degrades to "best effort" when a path is missing, so a
// response that gains a wrapper object keeps working as long as TextPath is
// still discoverable.
type ResponseMap struct {
	// TextPath yields the assistant's text. May point at a string or at an array
	// of parts, in which case every "text" field found is concatenated.
	TextPath string `yaml:"text"`

	// DeltaPath, when set, is read per SSE frame for incremental text. Without
	// it a stream is accumulated from TextPath on each frame.
	DeltaPath string `yaml:"delta,omitempty"`

	// ReasoningPath yields thinking text, if the platform exposes it.
	ReasoningPath string `yaml:"reasoning,omitempty"`

	// ConversationPath yields an id to reuse for the next turn.
	ConversationPath string `yaml:"conversation,omitempty"`

	// FinishPath yields a termination reason.
	FinishPath string `yaml:"finish,omitempty"`

	// UsagePath yields a token count object.
	UsagePath string `yaml:"usage,omitempty"`
	// PromptTokensPath / CompletionTokensPath locate counts inside UsagePath.
	PromptTokensPath     string `yaml:"prompt_tokens,omitempty"`
	CompletionTokensPath string `yaml:"completion_tokens,omitempty"`

	// DoneMarker ends an SSE stream when present in a frame's raw text.
	DoneMarker string `yaml:"done_marker,omitempty"`
	// ErrorPath locates an error message inside an otherwise 200 reply, which is
	// how these platforms report "not logged in" and "quota exhausted".
	ErrorPath string `yaml:"error,omitempty"`
}

// Known recipes for the platforms this build targets.
//
// These are STARTING POINTS, not verified contracts: the request shapes were
// inferred from the public web clients and MUST be confirmed against a live
// session. Each is marked with what remains unverified, so nobody mistakes an
// unverified recipe for a working integration.
var known = map[string]Recipe{
	"doubao_web": {
		// TODO(verify): path and body shape against a live doubao.com session.
		// The public client posts a bot/conversation envelope, not a flat prompt.
		ChatPath: "/api/conversation/chat",
		Stream:   true,
		Body: `{"messages":[{"role":"user","content":{"type":"text","text":{{text}}}}],` +
			`"bot_id":{{bot_id?}},"conversation_id":{{conversation?}}}`,
		Response: ResponseMap{
			TextPath:   "data.message.content",
			DeltaPath:  "data.delta",
			FinishPath: "data.finish_reason",
			// The web client signals "logged out" and "quota" in-band with 200.
			ErrorPath:  "error.message",
			DoneMarker: "[DONE]",
		},
		LoginURL:        "https://www.doubao.com/chat/",
		CookieDomains:   []string{"doubao.com", "byteoversea.com"},
		CheckURL:        "https://www.doubao.com/api/user/info",
		RequiredCookies: []string{"sessionid"},
		Headers: map[string]string{
			"Referer": "https://www.doubao.com/chat/",
			"Origin":  "https://www.doubao.com",
		},
	},

	"workbuddy": {
		// WorkBuddy is implemented by internal/upstream/workbuddy: OAuth device
		// authorization plus direct Chat Completions by default, with the older
		// cookie + ACP over SSE flow as fallback. The recipe exists for the
		// console's browser fallback: the cookies it stores are exactly what the
		// ACP adapter replays on the console API. ChatPath/Body are deliberately
		// empty; the Dedicated marker tells the recipe validator that this is
		// intentional.
		//
		// The values here are the GLOBAL defaults (www.workbuddy.ai). The console
		// overrides LoginURL/CookieDomains with the dedicated adapter's resolved
		// realm, so a CN deployment (X-Whalegate-Realm: cn) still captures
		// workbuddy.cn cookies.
		//
		// Verified against the live sites on 2026-12-16:
		//   - The global app is https://www.workbuddy.ai/app; the mainland build
		//     is a separate deployment (www.workbuddy.cn / copilot.tencent.com).
		//   - OAuth starts at POST {base}/v2/plugin/auth/state and redirects to
		//     {base}/login?platform=CLI&state=...
		//   - A turn creates a conversation (POST /console/as/conversations/),
		//     receives an ACP endpoint + bearer token, and POSTs a JSON-RPC batch
		//     to <endpoint>/bootstrap; updates arrive as SSE.
		Dedicated:     "workbuddy",
		LoginURL:      "https://www.workbuddy.ai/app",
		CookieDomains: []string{"workbuddy.ai"},
		Headers: map[string]string{
			"Referer": "https://www.workbuddy.ai/app",
			"Origin":  "https://www.workbuddy.ai",
		},
	},
}

// Known returns the built-in recipe for a platform type.
func Known(name string) (Recipe, bool) {
	r, ok := known[name]
	return r, ok
}

// KnownNames lists the platforms with a built-in recipe.
func KnownNames() []string {
	out := make([]string, 0, len(known))
	for k := range known {
		out = append(out, k)
	}
	return out
}
