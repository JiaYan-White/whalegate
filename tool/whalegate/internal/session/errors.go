package session

import "errors"

// Sentinel errors so callers can distinguish "never logged in" from "login is
// broken", which need different console actions.
var (
	// ErrNoSession means the platform has no saved login yet.
	ErrNoSession = errors.New("session: no saved login for this platform")
	// ErrEmptySession means a login exists but no cookie is currently valid.
	ErrEmptySession = errors.New("session: saved login has no unexpired cookies")
	// ErrExpired means the platform rejected the login (cookie revoked).
	ErrExpired = errors.New("session: login expired or revoked, re-login required")
)
