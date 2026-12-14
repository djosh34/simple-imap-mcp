package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	tunnelclient "github.com/openai/tunnel-client"

	"github.com/djosh34/simple-imap-mcp/internal/events"
)

// Handler serves the MCP server at /mcp for callers with the token.
//
// Its request limit fits one send with attachments up to maxAttachmentBytes
// as base64 (4/3 of the size) plus 1 MiB for the rest of the request.
func (s *Server) Handler(token string) (http.Handler, error) {
	srv, err := s.MCP(false)
	if err != nil {
		return nil, err
	}
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{
		Stateless:           true,
		JSONResponse:        true,
		MaxRequestBodyBytes: s.maxAttachmentBytes/3*4 + 4 + 1<<20,
		// End a tool call when its caller hangs up, so a stalled IMAP
		// server does not keep the call and its connection open.
		PropagateRequestCancellation: true,
	})
	want := []byte("Bearer " + token)
	mux := http.NewServeMux()
	mux.Handle("/mcp", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "missing or wrong token", http.StatusUnauthorized)
			return
		}
		mcpHandler.ServeHTTP(w, r)
	}))
	return mux, nil
}

// Listen serves Handler on addr until ctx ends.
func (s *Server) Listen(ctx context.Context, addr, token string) error {
	handler, err := s.Handler(token)
	if err != nil {
		return err
	}
	hs := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	shutdownDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(shutdownDone)
		// Let calls in progress, such as a send, finish for a few seconds.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err := hs.Shutdown(shutdownCtx); err != nil {
			log.Printf("listener shutdown: %v", err)
		}
	})
	log.Printf("listening on http://%s/mcp", addr)
	err = hs.ListenAndServe()
	if !errors.Is(err, http.ErrServerClosed) {
		stop()
		return fmt.Errorf("listener: %w", err)
	}
	<-shutdownDone
	return nil
}

// Tunnel connects the MCP server to ChatGPT through the OpenAI Secure MCP
// Tunnel, in memory, and runs until ctx ends or the tunnel client stops.
func (s *Server) Tunnel(ctx context.Context, tunnelID, key string) error {
	srv, err := s.MCP(true)
	if err != nil {
		return err
	}
	var serverSide mcp.Transport
	serverSide, tunnelSide := mcp.NewInMemoryTransports()
	if s.events != nil {
		serverSide = events.AdvertiseTransport{Transport: serverSide}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	srvDone := make(chan error, 1)
	go func() { srvDone <- srv.Run(ctx, serverSide) }()

	client, err := tunnelclient.New(tunnelclient.Config{
		TunnelID:  tunnelID,
		APIKey:    key,
		LogLevel:  slog.LevelWarn,
		LogWriter: os.Stderr,
	}, tunnelSide)
	if err != nil {
		return fmt.Errorf("tunnel: %w", err)
	}
	if err := client.Start(ctx); err != nil {
		return fmt.Errorf("tunnel: %w", err)
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		if err := client.Stop(stopCtx); err != nil {
			log.Printf("tunnel stop: %v", err)
		}
	}()
	if err := client.WaitUntilReady(ctx); err != nil {
		return fmt.Errorf("tunnel: waiting for the first poll: %w", err)
	}
	log.Printf("tunnel: connected")

	select {
	case <-ctx.Done():
		return nil
	case sig := <-client.Done():
		// The tunnel client handles SIGINT and SIGTERM itself.
		log.Printf("tunnel: stopped (%v)", sig)
		return nil
	case err := <-srvDone:
		if err == nil || errors.Is(err, io.EOF) {
			return errors.New("tunnel: the MCP session ended")
		}
		return fmt.Errorf("tunnel: MCP server: %w", err)
	}
}
