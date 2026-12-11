package hot

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type reviewTransport func(*http.Request) (*http.Response, error)

func (f reviewTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type reviewPartialBody struct{ sent bool }

func (b *reviewPartialBody) Read(p []byte) (int, error) {
	if b.sent {
		return 0, io.EOF
	}
	b.sent = true
	return copy(p, `{"ok":true}`), io.ErrUnexpectedEOF
}
func (*reviewPartialBody) Close() error { return nil }
func reviewClient(body func() io.ReadCloser) *Client {
	c := New("http://127.0.0.1:18500", "", time.Second, 3, 1)
	c.http.Transport = reviewTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: body()}, nil
	})
	return c
}
func TestRejectsTruncatedValidJSONResponse(t *testing.T) {
	c := reviewClient(func() io.ReadCloser { return &reviewPartialBody{} })
	if _, err := c.Set("abc", "https://8.8.8.8/", 0, "0"); err == nil {
		t.Fatal("truncated response accepted as successful write")
	}
}
func TestRejectsOversizedValidJSONPrefix(t *testing.T) {
	c := reviewClient(func() io.ReadCloser {
		return io.NopCloser(strings.NewReader(`{"ok":true}` + strings.Repeat(" ", 1<<20) + "garbage"))
	})
	if _, err := c.Set("abc", "https://8.8.8.8/", 0, "0"); err == nil {
		t.Fatal("oversized response accepted from its first MiB")
	}
}
func TestDoesNotRetryPermanent4xx(t *testing.T) {
	c := New("http://127.0.0.1:18500", "", time.Second, 3, 1)
	calls := 0
	c.http.Transport = reviewTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 409, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":"expired"}`))}, nil
	})
	_ = c.SetWithRetryContext(context.Background(), "abc", "https://8.8.8.8/", 0, "0")
	if calls != 1 {
		t.Fatalf("permanent 409 retried %d times", calls)
	}
}
