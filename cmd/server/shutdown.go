package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

type managedShutdown interface{ Shutdown(context.Context) bool }

// A stdin read or a tool handler can block after cancellation. Let main unwind
// its shutdown stack without waiting for the stdio serving goroutine in that case.
func serveExecutionStdio(ctx context.Context, managed managedShutdown, cleanupTimeout time.Duration, serve func(context.Context) error) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var err error
	if ctx.Err() == nil {
		done := make(chan error, 1)
		go func() { done <- serve(ctx) }()
		select {
		case err = <-done:
		case <-ctx.Done():
		}
	}
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		err = nil
	}
	cancel()
	cleanup, stop := context.WithTimeout(context.Background(), cleanupTimeout)
	defer stop()
	return managed.Shutdown(cleanup), err
}

// Keep Settings writable until MCP retirement has returned its durable receipts.
func closeSettingsRuntime(closeMCP, closeSettings, closeLive func()) {
	if closeMCP != nil {
		closeMCP()
	}
	closeSettings()
	if closeLive != nil {
		closeLive()
	}
}

func serveExecutionHTTP(ctx context.Context, srv *http.Server, managed managedShutdown, cleanupTimeout time.Duration) (bool, error) {
	return serveManagedHTTP(ctx, srv, managed, cleanupTimeout, srv.ListenAndServe)
}

func serveBoundExecutionHTTP(ctx context.Context, srv *http.Server, listener net.Listener, managed managedShutdown, cleanupTimeout time.Duration) (bool, error) {
	defer listener.Close()
	return serveManagedHTTP(ctx, srv, managed, cleanupTimeout, func() error { return srv.Serve(listener) })
}

func serveManagedHTTP(ctx context.Context, srv *http.Server, managed managedShutdown, cleanupTimeout time.Duration, serve func() error) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan bool, 1)
	go func() {
		<-ctx.Done()
		cleanup, stop := context.WithTimeout(context.Background(), cleanupTimeout)
		defer stop()
		done <- shutdownExecutionHTTP(cleanup, srv, managed)
	}()
	var err error
	if ctx.Err() == nil {
		err = serve()
	}
	cancel()
	clean := <-done
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return clean, err
}

// Stop listening immediately while managed cancellation/reaping and ordinary
// HTTP draining share one deadline. Returning false never discards the journal.
func shutdownExecutionHTTP(ctx context.Context, srv *http.Server, managed managedShutdown) bool {
	httpDone := make(chan error, 1)
	go func() { httpDone <- srv.Shutdown(ctx) }()
	clean := managed.Shutdown(ctx)
	select {
	case err := <-httpDone:
		if err != nil {
			_ = srv.Close()
			return false
		}
	case <-ctx.Done():
		_ = srv.Close()
		return false
	}
	return clean
}
