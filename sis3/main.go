package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"sis3/internal/texttask"
)

const shutdownTimeout = 10 * time.Second

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	listener, err := net.Listen("tcp", "127.0.0.1:8080")
	if err != nil {
		return err
	}
	service, err := texttask.NewService(texttask.TextAnalyzer{})
	if err != nil {
		listener.Close()
		return err
	}
	log.Printf("Text Analyzer listening on http://%s. Press Ctrl+C to stop.", listener.Addr())
	return serve(ctx, listener, service, shutdownTimeout)
}

func serve(ctx context.Context, listener net.Listener, service *texttask.Service, grace time.Duration) error {
	server := &http.Server{
		Handler:           routes(service),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
	}
	serveDone := make(chan struct{})
	var serveErr error
	go func() {
		serveErr = server.Serve(listener)
		close(serveDone)
	}()
	select {
	case <-ctx.Done():
	case <-serveDone:
	}

	// Both components share one time budget, independent of the stop signal.
	deadline, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	service.StopAccepting()
	httpErr := server.Shutdown(deadline)
	if httpErr != nil {
		_ = server.Close()
	}
	poolErr := service.ShutdownContext(deadline)
	<-serveDone
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	if err := errors.Join(httpErr, poolErr); err != nil {
		return errors.Join(serveErr, fmt.Errorf("shutdown: %w", err))
	}
	return serveErr
}
