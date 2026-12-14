// simple-imap-mcp is a small MCP server for one mail account over IMAP and
// SMTP, and a command line client for it.
//
//	simple-imap-mcp -config /etc/simple-imap-mcp.yaml
//	simple-imap-mcp [--config FILE] search|read|send|update [flags]
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/djosh34/simple-imap-mcp/internal/cli"
	"github.com/djosh34/simple-imap-mcp/internal/config"
	"github.com/djosh34/simple-imap-mcp/internal/events"
	"github.com/djosh34/simple-imap-mcp/internal/mail"
	"github.com/djosh34/simple-imap-mcp/internal/server"
)

func main() {
	if cli.IsCommand(os.Args[1:]) {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		code := cli.Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
		cancel()
		os.Exit(code)
	}
	configPath := flag.String("config", "", "path to the YAML config file")
	flag.Parse()
	if *configPath == "" || flag.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "usage: simple-imap-mcp -config <file>\n       simple-imap-mcp [--config <file>] search|read|send|update [flags]")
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
	var ev *events.Events
	if cfg.StateFile != "" {
		if ev, err = events.Load(cfg.StateFile, events.WebhookClient()); err != nil {
			return err
		}
	}
	srv := server.New(account, ev, cfg.MaxAttachmentBytes)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// Run the listener, the tunnel and the new-mail watcher side by side.
	// When one ends, for any reason, the others are stopped too.
	errs := make(chan error, 3)
	running := 0
	if cfg.Listen != "" {
		running++
		go func() { errs <- srv.Listen(ctx, cfg.Listen, cfg.Token) }()
	}
	if cfg.Tunnel.ID != "" {
		running++
		go func() { errs <- srv.Tunnel(ctx, cfg.Tunnel.ID, cfg.Tunnel.Key) }()
	}
	if ev != nil {
		running++
		go func() {
			err := account.Watch(ctx, ev)
			if err != nil {
				err = fmt.Errorf("watch INBOX: %w", err)
			}
			errs <- err
		}()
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
