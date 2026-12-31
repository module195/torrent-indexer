package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// An oversized q is refused before any handler runs; a normal one passes.
func Test_limitQueryMiddleware(t *testing.T) {
	long := strings.Repeat("a", maxQueryBytes+1)
	cases := []struct {
		path    string
		through bool
	}{
		{"/search?q=duna", true},
		{"/search?q=" + strings.Repeat("a", maxQueryBytes), true},
		{"/search?q=" + long, false},
		{"/indexers/rede_torrent?q=" + long, false},
		{"/indexers/multi?q=duna&q=" + long, false},
		{"/sources?v=2", true},
	}
	for _, c := range cases {
		reached := false
		next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true })
		rec := httptest.NewRecorder()
		limitQueryMiddleware(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, c.path, nil))
		if reached != c.through {
			t.Errorf("%.60s: reached handler = %v, want %v", c.path, reached, c.through)
		}
		if !c.through && rec.Code != http.StatusBadRequest {
			t.Errorf("%.60s: status = %d, want 400", c.path, rec.Code)
		}
	}
}

// SIGTERM (a deploy) lets the request in progress finish.
func Test_serveUntilFinishesRequests(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	started := make(chan struct{})
	srv := newHTTPServer(addr, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte("inteira"))
	}))
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveUntil(ctx, srv, 5*time.Second) }()
	body := make(chan string, 1)
	go func() {
		for range 50 {
			res, err := http.Get("http://" + addr)
			if err != nil {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			b, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			body <- string(b)
			return
		}
		body <- "sem resposta"
	}()
	<-started
	stop()
	if got := <-body; got != "inteira" {
		t.Errorf("response = %q", got)
	}
	if err := <-done; err != nil {
		t.Error(err)
	}
	// a port in use is an error at once, not a wait
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	if err := serveUntil(context.Background(), newHTTPServer(busy.Addr().String(), nil), time.Second); err == nil {
		t.Error("want the listen error")
	}
}
