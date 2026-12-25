package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/kasidit-wansudon/go-api-gateway/internal/config"
)

// startGateway runs the complete handler for a configuration file whose
// UPSTREAM placeholder is replaced by a test server.
func startGateway(t *testing.T, yaml string, upstream http.HandlerFunc) (*httptest.Server, *gateway, *config.Config) {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)

	path := filepath.Join(t.TempDir(), "gateway.yaml")
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(yaml, "UPSTREAM", up.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr, err := config.NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	gw, err := newGateway(mgr.Get(), zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gw.Close)
	srv := httptest.NewServer(gw.handler)
	t.Cleanup(srv.Close)
	return srv, gw, mgr.Get()
}

func get(t *testing.T, url string, header ...string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestSampleConfigurationsLoad(t *testing.T) {
	for _, name := range []string{"gateway.yaml", "gateway.local.yaml"} {
		mgr, err := config.NewManager(filepath.Join("..", "..", "configs", name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		gw, err := newGateway(mgr.Get(), zerolog.Nop())
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		gw.Close()
	}
}

func TestAuthRequiredRouteRejectsAnonymousRequests(t *testing.T) {
	reached := 0
	srv, _, cfg := startGateway(t, `
auth: {jwt_secret: test-secret, jwt_issuer: test}
admin: {enabled: false}
routes:
  - {path: /private, upstream: UPSTREAM, auth_required: true}
`, func(w http.ResponseWriter, _ *http.Request) { reached++ })

	if status, _ := get(t, srv.URL+"/private"); status != http.StatusUnauthorized {
		t.Errorf("without token: got %d, want 401", status)
	}
	if status, _ := get(t, srv.URL+"/private", "Authorization", "Bearer nonsense"); status != http.StatusUnauthorized {
		t.Errorf("bad token: got %d, want 401", status)
	}
	if reached != 0 {
		t.Fatalf("upstream was reached %d times without a valid token", reached)
	}

	token, err := newToken(cfg, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := get(t, srv.URL+"/private", "Authorization", "Bearer "+token); status != http.StatusOK {
		t.Errorf("valid token: got %d, want 200", status)
	}
}

func TestGlobalRateLimitCountsClientsNotConnections(t *testing.T) {
	srv, _, _ := startGateway(t, `
admin: {enabled: false}
rate_limit: {rate: 1, burst: 2, window: 1h}
routes:
  - {path: /a, upstream: UPSTREAM}
`, func(http.ResponseWriter, *http.Request) {})

	var got []int
	for i := 0; i < 3; i++ {
		// A new connection (new client port) and a forged address must not
		// give the client a fresh bucket.
		http.DefaultClient.CloseIdleConnections()
		status, _ := get(t, srv.URL+"/a", "X-Forwarded-For", strings.Repeat("1", i+1)+".2.3.4")
		got = append(got, status)
	}
	if got[0] != 200 || got[1] != 200 || got[2] != http.StatusTooManyRequests {
		t.Errorf("got %v, want [200 200 429]", got)
	}
}

func TestMetricsUseRoutePaths(t *testing.T) {
	srv, gw, _ := startGateway(t, `
admin: {enabled: false}
routes:
  - {path: /users, upstream: UPSTREAM}
`, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") })

	get(t, srv.URL+"/users/1")
	get(t, srv.URL+"/users/2")
	get(t, srv.URL+"/nothing-here")

	rec := httptest.NewRecorder()
	gw.recorder.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{
		`gateway_http_requests_total{method="GET",path="/users",status="200"} 2`,
		`gateway_http_requests_total{method="GET",path="unmatched",status="404"} 1`,
		`gateway_http_response_size_bytes_sum{method="GET",path="/users"} 10`,
		`gateway_http_active_requests{method="GET"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics lack %q", want)
		}
	}
}

func TestStreamedAnswersAreNotHeldBack(t *testing.T) {
	release := make(chan struct{})
	srv, _, _ := startGateway(t, `
admin: {enabled: false}
routes:
  - {path: /events, upstream: UPSTREAM}
`, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: 1\n\n")
		w.(http.Flusher).Flush()
		<-release
	})
	defer close(release)

	first := make(chan string, 1)
	go func() {
		resp, err := http.Get(srv.URL + "/events")
		if err != nil {
			first <- err.Error()
			return
		}
		defer resp.Body.Close()
		buf := make([]byte, 7)
		_, _ = io.ReadFull(resp.Body, buf)
		first <- string(buf)
	}()
	select {
	case got := <-first:
		if got != "data: 1" {
			t.Errorf("got %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first event did not arrive while the upstream was still sending")
	}
}
