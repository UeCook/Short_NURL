package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNullJSONIsNotSuccessfulAPIResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("null"))
	}))
	defer server.Close()
	if _, err := apiRequest(server.URL, "su_test", http.MethodGet, "/headless/api/stat", nil, false); err == nil {
		t.Fatal("HTTP 200 null accepted as successful API response")
	}
}
