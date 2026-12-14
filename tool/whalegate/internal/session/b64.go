package session

import "encoding/base64"

// base64 helpers shared by both sealer builds, so the DPAPI file does not have
// to import encoding/base64 itself.

func base64Encode(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func base64Decode(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }
