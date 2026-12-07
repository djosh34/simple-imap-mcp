// simple-imap-mcp is a small MCP server for one mail account over IMAP and SMTP.
//
//	simple-imap-mcp -config /etc/simple-imap-mcp.yaml
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/djosh34/simple-imap-mcp/internal/config"
	"github.com/djosh34/simple-imap-mcp/internal/mail"
	"github.com/djosh34/simple-imap-mcp/internal/server"
)

func main() {
	configPath := flag.String("config", "", "path to the YAML config file")
	flag.Parse()
	if *configPath == "" {
		fmt.Fprintln(os.Stderr, "usage: simple-imap-mcp -config <file>")
		os.Exit(2)
	}
	if err := run(*configPath); err != nil {
		log.Fatal(err)
	}
}

func run(configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	account, err := mail.New(cfg)
	if err != nil {
		return err
	}
	srv := server.New(account, cfg.MaxAttachmentBytes)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// Run the listener and the tunnel side by side. When one ends, for any
	// reason, the other is stopped too.
	errs := make(chan error, 2)
	running := 0
	if cfg.Listen != "" {
		running++
		go func() { errs <- srv.Listen(ctx, cfg.Listen, cfg.Token) }()
	}
	if cfg.Tunnel.ID != "" {
		running++
		go func() { errs <- srv.Tunnel(ctx, cfg.Tunnel.ID, cfg.Tunnel.Key) }()
	}
	var first error
	for range running {
		if err := <-errs; err != nil && first == nil {
			first = err
		}
		cancel()
	}
	return first
}
