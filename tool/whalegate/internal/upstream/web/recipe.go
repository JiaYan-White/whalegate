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
	// {{system}}, {{messages}} and {{conversation_id}} are substituted.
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
		// NOT IMPLEMENTED. Verified against the live site on 2026-12-15; the
		// previous entry here was fiction in every field, so it was replaced with
		// what the site actually does and left explicitly unusable.
		//
		// What is verified:
		//   - workbuddy.qq.com does not serve this product. It 302-redirects to
		//     www.workbuddy.cn (a marketing page); the app itself is at
		//     https://www.workbuddy.cn/app, assets on static.workbuddy.cn.
		//   - Cookies that matter live on workbuddy.cn, not qq.com. There is no
		//     "uin" cookie to require; the old RequiredCookies entry would have
		//     rejected every real login.
		//   - The app does NOT post a prompt to a chat endpoint. It is an ACP
		//     (Agent Client Protocol) client: it mints a credential with
		//     POST /im/api/buddy/session/acp-credential, then opens an SSE stream
		//     at the returned endpoint + "/acp" carrying `Acp-Connection-Id`,
		//     `Authorization: Bearer <token>` and `Last-Event-ID`, bootstrapping
		//     the turn with a POST to "/acp/bootstrap". History is read from
		//     <endpoint>/api/session/messages.
		//
		// A single JSON POST plus one text path cannot express that, so this
		// recipe is deliberately left without a ChatPath and marked
		// Unimplemented: configuring the platform captures the login (useful, and
		// the cookies are exactly what an ACP adapter will need) but any chat
		// attempt reports why instead of emitting a bare 404.
		Unimplemented: "workbuddy 走的是 ACP 协议（SSE + Acp-Connection-Id + bearer 令牌），" +
			"不是单次 JSON POST，网页会话 recipe 表达不了；需要专门的 ACP 适配器，登录已可用",
		LoginURL:      "https://www.workbuddy.cn/app",
		CookieDomains: []string{"workbuddy.cn"},
		Headers: map[string]string{
			"Referer": "https://www.workbuddy.cn/app",
			"Origin":  "https://www.workbuddy.cn",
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
