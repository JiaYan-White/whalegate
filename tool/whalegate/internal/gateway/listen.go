package gateway

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"whalegate/internal/webui"
)

// listenMain binds the shared listener.
//
// When the configured port is taken the caller may allow a fallback: a desktop
// launch should open a window rather than refuse to start over a busy port. The
// fallback stays on loopback — the gateway is a local tool and must never widen
// its reach as a side effect of a port collision.
func (s *Server) listenMain() (net.Listener, error) {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err == nil {
		return ln, nil
	}
	if !s.allowPortFallback {
		return nil, fmt.Errorf("gateway: listen %s: %w", s.cfg.Listen, err)
	}
	host, _, splitErr := net.SplitHostPort(s.cfg.Listen)
	if splitErr != nil || (host != "127.0.0.1" && host != "localhost") {
		return nil, fmt.Errorf("gateway: listen %s: %w", s.cfg.Listen, err)
	}
	// Port 0 asks the OS for any free port; loopback keeps it local.
	fallback, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		return nil, fmt.Errorf("gateway: listen %s: %w", s.cfg.Listen, err)
	}
	s.log.Warn("configured port busy, using a free one",
		"configured", s.cfg.Listen, "actual", fallback.Addr().String())
	return fallback, nil
}

// Addr is the address the shared listener actually bound to.
//
// It is only valid after Start; the console URL is built from it because a
// fallback port makes the configured one wrong.
func (s *Server) Addr() string {
	if s.addr != "" {
		return s.addr
	}
	return s.cfg.Listen
}

// ConsoleURL is the address a window or browser should open.
func (s *Server) ConsoleURL() string {
	addr := s.Addr()
	// A listener bound to an unspecified address still serves loopback.
	if strings.HasPrefix(addr, "0.0.0.0:") {
		addr = "127.0.0.1:" + strings.TrimPrefix(addr, "0.0.0.0:")
	} else if strings.HasPrefix(addr, "[::]:") {
		addr = "127.0.0.1:" + strings.TrimPrefix(addr, "[::]:")
	}
	return webui.IndexURL(addr)
}

// AllowPortFallback permits Start to move to a free port when the configured one
// is busy. It must be called before Start.
func (s *Server) AllowPortFallback(allow bool) { s.allowPortFallback = allow }

// Wait blocks until ctx is cancelled or a listener fails, then shuts down.
func (s *Server) Wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return s.Shutdown(shutdownCtx)
	case err := <-s.errCh:
		return err
	}
}
