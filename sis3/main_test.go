package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"sis3/internal/texttask"
)

// A standard HTTP client and server exchange real HTTP messages over net.Pipe.
type pipeListener struct {
	incoming chan net.Conn
	closed   chan struct{}
	once     sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.incoming:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.incoming <- server:
		return client, nil
	case <-l.closed:
	case <-ctx.Done():
	}
	client.Close()
	server.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, net.ErrClosed
}

func TestServerShutdown(t *testing.T) {
	for _, tc := range []struct {
		name      string
		grace     time.Duration
		wantState texttask.State
	}{
		{"drain", shutdownTimeout, texttask.Completed},
		{"deadline", 0, texttask.Failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			started := make(chan struct{})
			service := newService(t, processorFunc(func(ctx context.Context, text string) (texttask.Result, error) {
				close(started)
				select {
				case <-gate:
					return (texttask.TextAnalyzer{}).Analyze(ctx, text)
				case <-ctx.Done():
					return texttask.Result{}, ctx.Err()
				}
			}))
			defer release()
			listener := &pipeListener{incoming: make(chan net.Conn), closed: make(chan struct{})}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			done := make(chan error, 1)
			go func() { done <- serve(ctx, listener, service, tc.grace) }()
			client := &http.Client{Transport: &http.Transport{DialContext: listener.dial}, Timeout: 3 * time.Second}
			defer client.CloseIdleConnections()
			url := "http://test/tasks"
			resp, err := client.Post(url, "application/json", strings.NewReader(`{"text":"Hello Go"}`))
			if err != nil {
				t.Fatal(err)
			}
			var created taskResponse
			err = json.NewDecoder(resp.Body).Decode(&created)
			resp.Body.Close()
			if err != nil || resp.StatusCode != 202 || created.ID != 1 || created.Status != texttask.Queued {
				t.Fatalf("POST returned %d %+v, %v", resp.StatusCode, created, err)
			}
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("worker did not start")
			}
			stop()
			<-listener.closed
			if tc.wantState == texttask.Completed {
				release()
			}
			select {
			case err = <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("server did not stop")
			}
			if tc.wantState == texttask.Failed && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("shutdown returned %v, want a deadline error", err)
			}
			if tc.wantState == texttask.Completed && err != nil {
				t.Fatal(err)
			}
			service.Shutdown()
			task, err := service.Get(created.ID)
			if err != nil || task.State != tc.wantState {
				t.Fatalf("after shutdown: %+v, %v", task, err)
			}
			if tc.wantState == texttask.Failed {
				checkJSON(t, request(t.Context(), routes(service), "GET", "/tasks/1", ""), 200, `{"id":1,"status":"failed","error":"context canceled"}`)
			} else if task.Result != (texttask.Result{WordCount: 2, CharacterCount: 8, LineCount: 1}) {
				t.Fatalf("wrong final result: %+v", task.Result)
			}
			if _, err = service.CreateAndSubmit(t.Context(), "late"); !errors.Is(err, texttask.ErrStopped) {
				t.Fatalf("late submission returned %v", err)
			}
			if resp, err := client.Get(url + "/1"); err == nil {
				resp.Body.Close()
				t.Fatal("server still accepts HTTP requests")
			}
		})
	}
}
