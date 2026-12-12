package upstream

import (
	"context"

	"whalegate/internal/ir"
)

// Adapter is one outbound protocol implementation. Every platform resolves to
// exactly one adapter, chosen by its configured type.
type Adapter interface {
	// Name identifies the adapter in logs.
	Name() string
	// Stream runs a streaming turn, invoking emit for each IR event as it
	// arrives. It returns the accumulated result so the caller can close the
	// stream with a terminal event the upstream may not have sent itself.
	Stream(ctx context.Context, req *ir.Request, cred Credential, emit func(*ir.Event) error) (*Result, error)
	// Complete runs a non-streaming turn.
	Complete(ctx context.Context, req *ir.Request, cred Credential) (*Result, error)
	// Models lists upstream model ids.
	Models(ctx context.Context, cred Credential) ([]string, error)
}
