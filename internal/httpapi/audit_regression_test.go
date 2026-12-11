package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/UeCook/Short_NURL/internal/apikey"
	"github.com/UeCook/Short_NURL/internal/config"
	"github.com/UeCook/Short_NURL/internal/fslock"
	"github.com/UeCook/Short_NURL/internal/store"
)

type failingBody struct{ err error }

func (f failingBody) Read([]byte) (int, error) { return 0, f.err }
func (f failingBody) Close() error             { return nil }

func TestReadBodyCachesFailures(t *testing.T) {
	cfg := config.Default()
	cfg.Server.MaxBodyBytes = 3
	readErr := errors.New("unexpected EOF")
	for _, tc := range []struct {
		name        string
		contentSize int64
		tooLarge    bool
		err         error
	}{
		{"known-size", 4, true, nil},
		{"unknown-size", -1, true, nil},
		{"read-error", -1, false, readErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/create", strings.NewReader("body"))
			r.ContentLength = tc.contentSize
			if tc.err != nil {
				r.Body = failingBody{err: tc.err}
			}
			st := requestState{server: &Server{Cfg: cfg}, r: r}
			for attempt := 1; attempt <= 2; attempt++ {
				body, tooLarge, err := st.readBody()
				if body != nil || tooLarge != tc.tooLarge || !errors.Is(err, tc.err) {
					t.Fatalf("read %d: body=%q tooLarge=%t err=%v, want nil body, tooLarge=%t, err=%v",
						attempt, body, tooLarge, err, tc.tooLarge, tc.err)
				}
			}
		})
	}
}

func TestListPaginationRetainsGroupedContract(t *testing.T) {
	f := newProtectedFixture(t)
	if err := os.WriteFile(f.server.Cfg.PermPath, []byte(`{"d":{"b":{"id":"b"},"a":{"id":"a"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		path string
		id   string
		next any
	}{
		{"/api/list?limit=1&offset=0", "a", float64(1)},
		{"/headless/api/list?limit=1&offset=1", "b", nil},
	} {
		w := serveProtected(t, f.server, tc.path, f.resident)
		fields := responseFields(t, w)
		if w.Code != http.StatusOK || fields["next_offset"] != tc.next {
			t.Fatalf("page %d: %d %s", i, w.Code, w.Body)
		}
		items, ok := fields["permanent"].([]any)
		if !ok || len(items) != 1 || items[0].(map[string]any)["id"] != tc.id {
			t.Fatalf("page %d items = %v", i, fields)
		}
		if temporary, ok := fields["temporary"].([]any); !ok || len(temporary) != 0 {
			t.Fatalf("temporary group = %v", fields["temporary"])
		}
	}
}

func TestBodyReadErrorRejectedBeforeAuthAndOnetimeReservation(t *testing.T) {
	f := newProtectedFixture(t)

	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"io-error", errors.New("unexpected EOF"), http.StatusBadRequest, "bad_request"},
		{"timeout", context.DeadlineExceeded, http.StatusRequestTimeout, "request_timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/create", nil)
			r.RemoteAddr = "192.0.2.50:1234"
			r.Body = failingBody{err: tc.err}
			r.Header.Set("X-Token", f.onetime)
			w := httptest.NewRecorder()
			f.server.ServeHTTP(w, r)
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", w.Code, tc.wantStatus, w.Body.String())
			}
			fields := responseFields(t, w)
			if fields["code"] != tc.wantCode {
				t.Fatalf("code = %v, want %s", fields["code"], tc.wantCode)
			}
			st, err := f.server.Keys.Status()
			if err != nil || st.OnetimeCount != 1 || st.OnetimeReservedCount != 0 {
				t.Fatalf("one-time key was touched on body read failure: %+v err=%v", st, err)
			}
		})
	}
}

func TestKeyStoreConcurrentVerify(t *testing.T) {
	dir := t.TempDir()
	valid := apikey.New(filepath.Join(dir, "keys.json"), "+08:00", 7, 2)
	resident, err := valid.GenerateResident()
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r := valid.Verify(resident, []string{"resident"}); !r.OK {
				t.Errorf("concurrent verify failed: %+v", r)
			}
		}()
	}
	wg.Wait()
}

func TestCreatePermCleansExpiredTempConflict(t *testing.T) {
	f := newProtectedFixture(t)
	f.server.Cfg.Policy.ColdFallback = true

	// Pre-populate temp.json with an expired short code "sale".
	tempStore := store.New(f.server.Cfg.TempPath, f.server.Cfg.Site.TzOffset)
	if err := tempStore.ReadWrite(func(d store.Data) error {
		d["sale"] = map[string]any{
			"id":   "sale",
			"url":  "https://8.8.8.8/old-temp",
			"lurl": "https://s.example.com/sale",
			"t":    "2000-01-01T00:00:00+08:00",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	r := httptest.NewRequest(http.MethodPost, "/api/create",
		strings.NewReader(`{"url":"https://8.8.8.8/new-perm","code":"sale","ttl":0}`))
	r.RemoteAddr = "192.0.2.51:1234"
	r.Header.Set("X-Token", f.resident)
	w := httptest.NewRecorder()
	f.server.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("creating perm with expired temp code failed: %d %s", w.Code, w.Body.String())
	}

	permData, err := f.server.Links.Perm.Read()
	if err != nil || !permData.Has("sale") {
		t.Fatalf("perm entry missing: %v, err=%v", permData, err)
	}
	tempData, err := f.server.Links.Temp.Read()
	if err != nil || tempData.Has("sale") {
		t.Fatalf("expired temp entry was not cleaned from temp.json: %v, err=%v", tempData, err)
	}
}

func TestDeleteContextCancelsWhileColdStoreLocked(t *testing.T) {
	f := newProtectedFixture(t)
	f.server.Cfg.Policy.ColdFallback = true

	// Seed a permanent entry.
	permStore := store.New(f.server.Cfg.PermPath, f.server.Cfg.Site.TzOffset)
	if err := permStore.ReadWrite(func(d store.Data) error {
		d["abcd"] = map[string]any{
			"id":   "abcd",
			"url":  "https://8.8.8.8/target",
			"lurl": "https://s.example.com/abcd",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Hold the cold lock externally so DeleteContext must wait.
	unlock, err := fslock.Acquire(f.server.Cfg.PermPath+".lock", false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	r := httptest.NewRequest(http.MethodPost, "/api/delete", strings.NewReader(`{"code":"abcd"}`)).WithContext(ctx)
	r.RemoteAddr = "192.0.2.52:1234"
	r.Header.Set("X-Token", f.resident)
	w := httptest.NewRecorder()
	start := time.Now()
	f.server.ServeHTTP(w, r)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("delete ignored context deadline: elapsed=%v", elapsed)
	}
	if w.Code != http.StatusGatewayTimeout {
		t.Fatalf("expected 504 delete_timeout, got %d %s", w.Code, w.Body.String())
	}
	if f.server.guard.active != 0 {
		t.Fatalf("concurrency slot leaked after delete timeout: active=%d", f.server.guard.active)
	}
}

func TestDeleteAndGetTrimWhitespaceCode(t *testing.T) {
	f := newProtectedFixture(t)
	f.server.Cfg.Policy.ColdFallback = true

	permStore := store.New(f.server.Cfg.PermPath, f.server.Cfg.Site.TzOffset)
	if err := permStore.ReadWrite(func(d store.Data) error {
		d["ab12"] = map[string]any{
			"id":   "ab12",
			"url":  "https://8.8.8.8/ws",
			"lurl": "https://s.example.com/ab12",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	authRes := f.server.Auth.Authenticate(f.resident, []string{"resident"})
	if !authRes.Success {
		t.Fatalf("auth failed: %+v", authRes)
	}
	if got := f.server.Links.Get(authRes.Ctx, "  AB12  "); !got.OK {
		t.Fatalf("Get with surrounding spaces failed: %+v", got)
	}
	if del := f.server.Links.Delete(authRes.Ctx, "  AB12  "); !del.OK {
		t.Fatalf("Delete with surrounding spaces failed: %+v", del)
	}
}

func TestStoreWithBothLocksRejectsEquivalentUncleanPaths(t *testing.T) {
	dir := t.TempDir()
	a := store.New(filepath.Join(dir, "perm.json"), "+08:00")
	b := store.New(dir+string(os.PathSeparator)+"sub"+string(os.PathSeparator)+".."+string(os.PathSeparator)+"perm.json", "+08:00")
	if _, err := store.WithBothLocks(a, b, func(map[string]store.Data) (*store.TxResult, error) {
		return &store.TxResult{}, nil
	}); err == nil {
		t.Fatal("equivalent uncleaned paths were not rejected")
	}
}
