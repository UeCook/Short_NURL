package hot

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
func (e errReader) Close() error             { return nil }

func TestClientRetryBoundsAndNo4xxRetry(t *testing.T) {
	c := New("http://127.0.0.1:18500", "", 2*time.Second, 100, 100000)
	if c.maxRetries != 10 {
		t.Fatalf("maxRetries not clamped: %d", c.maxRetries)
	}
	if c.backoff != 10*time.Second {
		t.Fatalf("backoff not clamped: %v", c.backoff)
	}
	for i := 0; i < 80; i++ {
		d := c.retryDelay(i)
		if d <= 0 || d > 30*time.Second {
			t.Fatalf("retryDelay(%d) = %v out of bounds", i, d)
		}
	}

	var calls atomic.Int32
	c = New("http://127.0.0.1:18500", "", 2*time.Second, 3, 1)
	c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{
			StatusCode: http.StatusConflict,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"temporary link expired"}`)),
		}, nil
	})
	err := c.SetWithRetryContext(context.Background(), "abc", "https://8.8.8.8/", 10, "2099-01-01T00:00:00+00:00")
	if err == nil {
		t.Fatal("expected 409 error")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("409 conflict must not retry, calls = %d", got)
	}
}

func TestClientReportsReadErrorsAndOversizedBody(t *testing.T) {
	c := New("http://127.0.0.1:18500", "", 2*time.Second, 1, 1)
	c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       errReader{err: errors.New("connection reset")},
		}, nil
	})
	if _, err := c.Set("abc", "https://8.8.8.8/", 0, "0"); err == nil {
		t.Fatal("expected body read error")
	}
	if c.LastError() == nil || c.LastError().Type != "transport" {
		t.Fatalf("lastError = %+v, want transport", c.LastError())
	}
	if _, _, ok := c.Stat(); ok || c.LastError() == nil || c.LastError().Type != "transport" {
		t.Fatalf("stat lastError = %+v, want transport", c.LastError())
	}

	oversized := strings.Repeat("a", maxInternalResponseBytes+16)
	c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(oversized)),
		}, nil
	})
	if _, err := c.Set("abc", "https://8.8.8.8/", 0, "0"); err == nil {
		t.Fatal("expected oversized error")
	}
	if c.LastError() == nil || c.LastError().Type != "response" {
		t.Fatalf("oversized lastError = %+v, want response", c.LastError())
	}
}

func TestDeleteWithRetryContextHonorsCancel(t *testing.T) {
	var calls atomic.Int32
	c := New("http://127.0.0.1:18500", "", 2*time.Second, 3, 500)
	c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{
			StatusCode: http.StatusInternalServerError,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"boom"}`)),
		}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if ok := c.DeleteWithRetryContext(ctx, "abc", "perm"); ok {
		t.Fatal("expected canceled delete to return false")
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("DeleteWithRetryContext did not stop on cancel: elapsed=%v", elapsed)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 attempt before cancel, got %d", got)
	}
}
