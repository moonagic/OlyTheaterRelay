package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestFetchJSON(t *testing.T) {
	var gotAuth, gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"abc"`)
		w.WriteHeader(200)
		w.Write([]byte(`{"id":1}`))
	}))
	defer srv.Close()

	c := New(srv.URL, srv.URL, "secret-token", 2*time.Second)
	resp, err := c.FetchJSON(context.Background(), "/movie/1", "language=zh-CN")
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != 200 || string(resp.Body) != `{"id":1}` || resp.ETag != `"abc"` {
		t.Fatalf("unexpected resp: %+v", resp)
	}
	if gotAuth != "Bearer secret-token" || gotPath != "/movie/1" || gotQuery != "language=zh-CN" {
		t.Fatalf("unexpected upstream request: auth=%q path=%q query=%q", gotAuth, gotPath, gotQuery)
	}
}

func TestFetchJSONRetryAfterAndTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			time.Sleep(300 * time.Millisecond)
			w.WriteHeader(200)
			return
		}
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(429)
	}))
	defer srv.Close()

	c := New(srv.URL, srv.URL, "tok", 100*time.Millisecond)
	resp, err := c.FetchJSON(context.Background(), "/rate", "")
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != 429 || resp.RetryAfter != 7 {
		t.Fatalf("unexpected resp: %+v", resp)
	}
	if _, err := c.FetchJSON(context.Background(), "/slow", ""); !IsTimeout(err) {
		t.Fatalf("expected timeout error, got %v", err)
	}
}
