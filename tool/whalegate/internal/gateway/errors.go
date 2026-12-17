package gateway

import (
	"encoding/json"
	"net/http"

	"whalegate/internal/protocol/anthropic"
	"whalegate/internal/protocol/chat"
	"whalegate/internal/protocol/responses"
)

// wireDialect is the client-facing error vocabulary of one request.
//
// The gateway serves three wire protocols on the same listener. An error must
// be shaped like the protocol the client spoke: an Anthropic SDK reads
// {"type":"error","error":{"type":...,"message":...}}, a Chat SDK reads
// {"error":{"message":...,"type":...,"code":...}}, and Responses reads
// {"error":{"code":...,"message":...}}. Answering a Claude Code request with a
// Responses envelope makes its error parser report "missing error.type" instead
// of the actual problem.
type wireDialect string

const (
	dialectResponses wireDialect = "responses"
	dialectChat      wireDialect = "chat"
	dialectMessages  wireDialect = "messages"
)

// dialectForPath picks the error vocabulary of a /v1/... path. Anything not a
// Messages or Chat endpoint keeps the Responses shape (also what the console's
// /api/* handlers use, since they never carry a dialectWriter).
func dialectForPath(path string) wireDialect {
	switch {
	case path == "/v1/messages" || path == "/v1/messages/count_tokens":
		return dialectMessages
	case path == "/v1/chat/completions":
		return dialectChat
	default:
		return dialectResponses
	}
}

// dialectOf unwraps the dispatch writer chain to find the dialect recorded for
// this request. Console requests and unit-test recorders have no dialect and
// keep the Responses envelope.
func dialectOf(w http.ResponseWriter) wireDialect {
	for {
		switch v := w.(type) {
		case *statusWriter:
			if v.dialect != "" {
				return v.dialect
			}
			return dialectResponses
		case interface{ Unwrap() http.ResponseWriter }:
			w = v.Unwrap()
		default:
			return dialectResponses
		}
	}
}

// writeError writes the error envelope for the request's dialect and records
// the failure on the request log. Retry-After, when a caller set it, is kept
// verbatim in every dialect.
func writeError(w http.ResponseWriter, status int, code, msg string) {
	// Record the code and message on the dispatch recorder. Do NOT re-wrap the
	// writer here: SyscallConn/ReaderFrom/Hijacker/Pusher must keep working on
	// the original chain, only the error envelope needs the dialect.
	for cur := w; cur != nil; {
		if sw, ok := cur.(*statusWriter); ok {
			sw.setError(code, msg)
			break
		}
		u, ok := cur.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		cur = u.Unwrap()
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	var body any
	switch dialectOf(w) {
	case dialectMessages:
		var env anthropic.ErrorEnvelope
		env.Type = "error"
		env.Error.Type = anthropicErrorType(status, code)
		env.Error.Message = msg
		body = &env
	case dialectChat:
		body = json.RawMessage(chat.ErrorBody(code, msg))
	default:
		body = responses.ErrorEnvelope{Error: responses.APIError{Code: code, Message: msg}}
	}
	_ = json.NewEncoder(w).Encode(body)
}

// anthropicErrorType maps our status/code pair onto the Anthropic error types
// SDKs branch on. Codes we invent internally (login_required, platform_busy,
// ...) are classified by HTTP status; a client only needs the right family.
func anthropicErrorType(status int, code string) string {
	switch code {
	case "invalid_api_key", "login_required", "login_expired":
		return "authentication_error"
	case "rate_limit_error", "platform_rate_limited", "platform_busy", "busy":
		return "rate_limit_error"
	}
	switch status {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusServiceUnavailable:
		return "overloaded_error"
	default:
		if status >= 500 {
			return "api_error"
		}
		return "invalid_request_error"
	}
}
