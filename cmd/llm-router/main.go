package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Askeban/llm-router-go/internal/gateway"
)

func main() {
	configPath := flag.String("config", "configs/router.example.yaml", "Path to LLM router YAML configuration")
	validateOnly := flag.Bool("validate", false, "Validate config, CEL rules, and auth keys then exit")
	flag.Parse()

	cfg, err := gateway.LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "CONFIG ERROR: %v\n", err)
		os.Exit(1)
	}

	srv, err := gateway.NewServer(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "INIT ERROR: %v\n", err)
		os.Exit(1)
	}

	if *validateOnly {
		fmt.Printf("CONFIG VALID: mode=%s strategy=%s models=%d\n", cfg.Mode, cfg.Routing.Strategy, len(cfg.Models))
		return
	}

	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
		WriteTimeout:      0, // Keep 0 for SSE streaming
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	errCh := make(chan error, 1)
	go func() {
		slog.Info("Starting llm-router-go", "addr", cfg.Listen, "mode", cfg.Mode, "strategy", cfg.Routing.Strategy, "models", len(cfg.Models))
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		slog.Error("Server failed", "err", err)
		os.Exit(1)
	case <-sigCh:
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(ctx); err != nil {
		slog.Error("Server shutdown error", "err", err)
		os.Exit(1)
	}
}
