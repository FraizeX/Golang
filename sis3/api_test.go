package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"sis3/internal/texttask"
)

type processorFunc func(context.Context, string) (texttask.Result, error)

func (f processorFunc) Analyze(ctx context.Context, text string) (texttask.Result, error) {
	return f(ctx, text)
}

func newService(t *testing.T, p texttask.Processor) *texttask.Service {
	t.Helper()
	service, err := texttask.NewService(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Shutdown)
	return service
}

func request(ctx context.Context, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(w, r)
	return w
}

func checkJSON(t *testing.T, w *httptest.ResponseRecorder, code int, want string) {
	t.Helper()
	var gotBody, wantBody any
	if err := json.Unmarshal(w.Body.Bytes(), &gotBody); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &wantBody); err != nil {
		t.Fatal(err)
	}
	if w.Code != code || w.Header().Get("Content-Type") != "application/json" || !reflect.DeepEqual(gotBody, wantBody) {
		t.Fatalf("got %d %s, want %d %s", w.Code, w.Body.String(), code, want)
	}
}

func TestInputAndLookupErrors(t *testing.T) {
	h := routes(newService(t, texttask.TextAnalyzer{}))
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"POST", "/tasks", `{"text":`, 400},
		{"POST", "/tasks", `{"text":"ok"} {}`, 400},
		{"POST", "/tasks", `{"text":42}`, 400},
		{"POST", "/tasks", `{}`, 400},
		{"POST", "/tasks", `{"text":" \n "}`, 400},
		{"POST", "/tasks", "{\"text\":\"\xff\"}", 400},
		{"POST", "/tasks", strings.Repeat("x", 1<<20+1), 413},
		{"GET", "/tasks/bad", "", 400},
		{"GET", "/tasks/0", "", 400},
		{"GET", "/tasks/99", "", 404},
	} {
		w := request(t.Context(), h, tc.method, tc.path, tc.body)
		var body struct{ Error string }
		if w.Code != tc.status || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Error == "" {
			t.Fatalf("%s %s returned %d %s, want %d and error", tc.method, tc.path, w.Code, w.Body.String(), tc.status)
		}
	}
	w := request(t.Context(), h, "DELETE", "/tasks/1", "")
	if w.Code != 405 || !strings.Contains(w.Header().Get("Allow"), "GET") {
		t.Fatalf("wrong method: %d, Allow=%q", w.Code, w.Header().Get("Allow"))
	}
}

func TestHTTPAdmissionProcessingAndDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		release := sync.OnceFunc(func() { close(gate) })
		service := newService(t, processorFunc(func(ctx context.Context, text string) (texttask.Result, error) {
			select {
			case <-gate:
				return (texttask.TextAnalyzer{}).Analyze(ctx, text)
			case <-ctx.Done():
				return texttask.Result{}, ctx.Err()
			}
		}))
		defer release()
		h := routes(service)
		body := `{"text":"Hello Go world"}`
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		checkJSON(t, request(ctx, h, "POST", "/tasks", body), 408, `{"error":"context canceled"}`)

		for id := 1; id <= 5; id++ {
			client, disconnect := context.WithCancel(t.Context())
			w := request(client, h, "POST", "/tasks", body)
			disconnect() // End each request before allowing its job to finish.
			checkJSON(t, w, 202, fmt.Sprintf(`{"id":%d,"status":"queued"}`, id))
			if w.Header().Get("Location") != fmt.Sprintf("/tasks/%d", id) {
				t.Fatalf("wrong location for task %d", id)
			}
			synctest.Wait() // Let an available worker take the job.
		}
		checkJSON(t, request(t.Context(), h, "GET", "/tasks/1", ""), 200, `{"id":1,"status":"processing"}`)
		checkJSON(t, request(t.Context(), h, "GET", "/tasks/5", ""), 200, `{"id":5,"status":"queued"}`)
		checkJSON(t, request(t.Context(), h, "POST", "/tasks", body), 503, `{"error":"task queue is full"}`)
		checkJSON(t, request(t.Context(), h, "GET", "/tasks/6", ""), 404, `{"error":"task not found: id=6"}`)

		service.StopAccepting()
		checkJSON(t, request(t.Context(), h, "POST", "/tasks", body), 503, `{"error":"worker pool is stopped"}`)
		release()
		service.Shutdown()
		for id := 1; id <= 5; id++ {
			want := fmt.Sprintf(`{"id":%d,"status":"completed","result":{"words":3,"characters":14,"lines":1}}`, id)
			checkJSON(t, request(t.Context(), h, "GET", fmt.Sprintf("/tasks/%d", id), ""), 200, want)
		}
	})
}

func TestConcurrentHTTPRequests(t *testing.T) {
	service := newService(t, texttask.TextAnalyzer{})
	h := routes(service)
	const clients = 40
	type response struct {
		text        string
		create, get *httptest.ResponseRecorder
	}
	start := make(chan struct{})
	replies := make(chan response, clients)
	for i := 1; i <= clients; i++ {
		go func() {
			<-start
			input := strings.Repeat("x", i)
			w := request(t.Context(), h, "POST", "/tasks", fmt.Sprintf(`{"text":%q}`, input))
			reply := response{text: input, create: w}
			if w.Code == 202 {
				reply.get = request(t.Context(), h, "GET", w.Header().Get("Location"), "")
			}
			replies <- reply
		}()
	}
	close(start)
	seen := make(map[int]string)
	for range clients {
		r := <-replies
		if r.create.Code == 503 {
			checkJSON(t, r.create, 503, `{"error":"task queue is full"}`)
			continue
		}
		var created, fetched taskResponse
		if r.create.Code != 202 || json.Unmarshal(r.create.Body.Bytes(), &created) != nil || created.ID < 1 || created.Status != texttask.Queued {
			t.Fatalf("unexpected POST: %d %s", r.create.Code, r.create.Body.String())
		}
		if r.get.Code != 200 || json.Unmarshal(r.get.Body.Bytes(), &fetched) != nil || fetched.ID != created.ID {
			t.Fatalf("unexpected GET for %d: %d %s", created.ID, r.get.Code, r.get.Body.String())
		}
		if _, exists := seen[created.ID]; exists {
			t.Fatalf("duplicate ID %d", created.ID)
		}
		seen[created.ID] = r.text
	}
	if len(seen) == 0 {
		t.Fatal("no request accepted")
	}
	service.Shutdown()
	for id, input := range seen {
		want := fmt.Sprintf(`{"id":%d,"status":"completed","result":{"words":1,"characters":%d,"lines":1}}`, id, len(input))
		checkJSON(t, request(t.Context(), h, "GET", fmt.Sprintf("/tasks/%d", id), ""), 200, want)
	}
}
