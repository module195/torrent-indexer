package requester

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// crashingSolver lists its sessions forever, like FlareSolverr does, and
// fails every request on a session in dead.
type crashingSolver struct {
	mu        sync.Mutex
	created   int
	message   string
	dead      map[string]bool
	destroyed []string
}

func (c *crashingSolver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		_, _ = w.Write([]byte(`{"msg":"FlareSolverr is ready!"}`))
		return
	}
	var body struct{ Cmd, Session string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	c.mu.Lock()
	defer c.mu.Unlock()
	switch body.Cmd {
	case "sessions.list":
		_, _ = w.Write([]byte(emptyList))
	case "sessions.create":
		c.created++
		_, _ = fmt.Fprintf(w, `{"status":"ok","session":"s-%d"}`, c.created)
	case "sessions.destroy":
		c.destroyed = append(c.destroyed, body.Session)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	default:
		if c.dead[body.Session] {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprintf(w, `{"status":"error","message":%q}`, c.message)
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","solution":{"url":"https://example.com/","status":200,"response":"<html><body>ok</body></html>"}}`))
	}
}

// comando_torrents answered "tab crashed" to every search on 24/12/2026: the
// crashed session went back to the pool and was drawn again.
func TestCrashedSessionIsReplaced(t *testing.T) {
	c := &crashingSolver{
		message: "Error: Error solving the challenge. Message: tab crashed\n  (Session info: chrome=142)",
		dead:    map[string]bool{"s-1": true},
	}
	srv := httptest.NewServer(c)
	defer srv.Close()

	f := NewFlareSolverr(srv.URL, 5000, 1)
	body, err := f.Get(t.Context(), "https://example.com/", 1)
	if err != nil {
		t.Fatalf("the retry should use the new session: %v", err)
	}
	_ = body.Close()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !slices.Equal(c.destroyed, []string{"s-1"}) || c.created != 2 {
		t.Errorf("destroyed %v, created %d; want [s-1] and 2", c.destroyed, c.created)
	}
}

// A timeout says nothing about the browser: the session is kept.
func TestSolverTimeoutKeepsSession(t *testing.T) {
	c := &crashingSolver{
		message: "Error: Error solving the challenge. Timeout after 30.0 seconds.",
		dead:    map[string]bool{"s-1": true},
	}
	srv := httptest.NewServer(c)
	defer srv.Close()

	f := NewFlareSolverr(srv.URL, 5000, 1)
	if _, err := f.Get(t.Context(), "https://example.com/", 0); err == nil {
		t.Fatal("want an error")
	}
	if f.SessionsAvailable() != 1 || c.created != 1 || len(c.destroyed) != 0 {
		t.Errorf("available %d, created %d, destroyed %v; want the same session back", f.SessionsAvailable(), c.created, c.destroyed)
	}
}

// The solver's browser follows redirects on its own: a page that ended on an
// internal address is refused.
func TestSolverFinalURLIsChecked(t *testing.T) {
	for final, blocked := range map[string]bool{
		"http://127.0.0.1:7006/sources": true,
		"http://10.0.0.5/":              true,
		"chrome-error://chromewebdata/": true,
		"https://93.184.215.14/pagina":  false,
	} {
		srv := solverAnswering(t, emptyList, func(string) string {
			return `{"status":"ok","solution":{"url":"` + final + `","status":200,"response":"<html><body>x</body></html>"}}`
		})
		f := NewFlareSolverr(srv.URL, 5000, 1)
		NewRequester(f, nil, time.Second)
		_, err := f.Get(t.Context(), "https://example.com/", 0)
		if got := errors.Is(err, ErrBlockedDestination); got != blocked {
			t.Errorf("%s: err = %v, want blocked = %v", final, err, blocked)
		}
		if err != nil && !strings.Contains(err.Error(), "https://example.com/") {
			t.Errorf("error should name the page: %v", err)
		}
	}
}
