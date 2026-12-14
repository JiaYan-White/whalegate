package web

import "encoding/json"

// jsonUnmarshal keeps the JSON dependency in one small file so adapter.go does
// not grow an encoding/json import purely for a single call.
func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }
