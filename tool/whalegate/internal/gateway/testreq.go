package gateway

import "whalegate/internal/ir"

// testRequest builds the tiny prompt the console sends when the user presses
// "test".
//
// It is deliberately trivial: the goal is to prove the credential, the TLS path
// and the protocol translation work, not to measure model quality. A reply of any
// shape proves the chain, so the prompt asks for two words rather than solving
// anything.
func testRequest(model string) *ir.Request {
	return &ir.Request{
		Model: model,
		Input: []ir.Item{{
			Kind: ir.KindMessage, Role: ir.RoleUser,
			Content: []ir.Part{{Type: ir.PartInputText, Text: "Reply with exactly: WHALE OK"}},
		}},
		Instructions: "You are a connectivity probe. Answer with the two words requested and nothing else.",
		Store:        boolPtr(false),
	}
}

func boolPtr(b bool) *bool { return &b }
