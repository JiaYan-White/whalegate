//go:build windows

package session

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// DPAPISealer seals secrets with Windows DPAPI under the CURRENT USER.
//
// Why DPAPI and not a local AES key: the key material never has to be stored,
// guessed at, or protected by the program itself. Windows derives it from the
// user's logon credentials, so the vault file is only readable by that same user
// on that same machine — copying it elsewhere yields ciphertext nobody can open.
// A hardcoded AES key, by contrast, would be extractable from the binary.
type DPAPISealer struct{}

// NewSealer returns the platform sealer.
func NewSealer() Sealer { return DPAPISealer{} }

// Name identifies the sealer in the console.
func (DPAPISealer) Name() string { return "windows-dpapi" }

// SealString encrypts one secret and returns base64 ciphertext.
func (s DPAPISealer) SealString(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	in := []byte(plain)
	var out windows.DataBlob
	err := windows.CryptProtectData(
		&windows.DataBlob{Data: &in[0], Size: uint32(len(in))},
		nil, // description
		nil, // optional entropy
		0,   // reserved
		nil, // prompt struct
		0,   // flags: user-scoped, no UI
		&out,
	)
	if err != nil {
		return "", fmt.Errorf("dpapi: protect: %w", err)
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	buf := unsafe.Slice(out.Data, out.Size)
	return base64Encode(buf), nil
}

// OpenString decrypts base64 ciphertext produced by SealString.
func (s DPAPISealer) OpenString(sealed string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	raw, err := base64Decode(sealed)
	if err != nil {
		return "", fmt.Errorf("dpapi: bad base64: %w", err)
	}
	if len(raw) == 0 {
		return "", nil
	}
	var out windows.DataBlob
	err = windows.CryptUnprotectData(
		&windows.DataBlob{Data: &raw[0], Size: uint32(len(raw))},
		nil, nil, 0, nil,
		0,
		&out,
	)
	if err != nil {
		return "", fmt.Errorf("dpapi: unprotect: %w", err)
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	buf := unsafe.Slice(out.Data, out.Size)
	return string(buf), nil
}

// Available reports whether DPAPI works in this process.
func Available() bool {
	ctx, err := NewSealer().SealString("whalegate-selftest")
	if err != nil {
		return false
	}
	plain, err := NewSealer().OpenString(ctx)
	return err == nil && plain == "whalegate-selftest"
}
