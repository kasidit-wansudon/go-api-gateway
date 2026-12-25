package main

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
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
	srv := httptest.NewUnstartedServer(gw.handler)
	srv.Config.ReadTimeout = mgr.Get().Server.ReadTimeout
	srv.Config.WriteTimeout = mgr.Get().Server.WriteTimeout
	srv.Start()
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

func TestHangingRedisDoesNotHoldRequests(t *testing.T) {
	// Accepts connections and never answers, like a frozen server.
	redis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer redis.Close()
	srv, _, _ := startGateway(t, `
admin: {enabled: false}
rate_limit: {rate: 1, burst: 1, window: 1h}
redis: {enabled: true, host: 127.0.0.1, port: `+strconv.Itoa(redis.Addr().(*net.TCPAddr).Port)+`}
routes:
  - {path: /a, upstream: UPSTREAM}
`, func(http.ResponseWriter, *http.Request) {})

	for _, want := range []int{http.StatusOK, http.StatusTooManyRequests} {
		start := time.Now()
		if status, _ := get(t, srv.URL+"/a"); status != want {
			t.Errorf("got %d, want %d", status, want)
		}
		if took := time.Since(start); took > 2*time.Second {
			t.Errorf("answer took %s", took)
		}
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

func TestHeadersOfTheGatewayAreNotDoubled(t *testing.T) {
	srv, _, _ := startGateway(t, `
admin: {enabled: false}
routes:
  - {path: /a, upstream: UPSTREAM}
`, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "https://shop.example")
		w.Header().Set("Access-Control-Expose-Headers", "X-Total")
		w.Header().Set("X-Request-ID", r.Header.Get("X-Request-ID"))
	})
	resp, err := http.Get(srv.URL + "/a")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Values("Access-Control-Allow-Origin"); len(got) != 1 || got[0] != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q, want one *", got)
	}
	if got := resp.Header.Values("X-Request-ID"); len(got) != 1 || got[0] == "" {
		t.Errorf("X-Request-ID = %q, want one", got)
	}
	if got := resp.Header.Get("Access-Control-Expose-Headers"); got != "X-Total" {
		t.Errorf("header of the upstream was lost: %q", got)
	}
}

func TestBrokenOffAnswersAreCountedAndLogged(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, _ = io.WriteString(w, "only this")
	}))
	defer up.Close()
	var logs bytes.Buffer
	gw, err := newGateway(&config.Config{
		Metrics: config.MetricsConfig{Enabled: true},
		Routes:  []config.RouteConfig{{Path: "/a", Upstream: up.URL}},
	}, zerolog.New(&logs))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw.handler)
	resp, err := http.Get(srv.URL + "/a")
	if err == nil {
		_, err = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
	if err == nil {
		t.Error("the client did not notice that the answer is incomplete")
	}
	srv.Close() // waits for the request, so that the log can be read

	rec := httptest.NewRecorder()
	gw.recorder.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if want := `gateway_http_requests_total{method="GET",path="/a",status="200"} 1`; !strings.Contains(rec.Body.String(), want) {
		t.Errorf("metrics lack %q", want)
	}
	if got := strings.Count(logs.String(), `"message":"request aborted"`); got != 1 {
		t.Errorf("%d lines for the request, want 1:\n%s", got, logs.String())
	}
	if !strings.Contains(logs.String(), `"message":"httputil: ReverseProxy read error during body copy`) {
		t.Errorf("the reason is not in the log:\n%s", logs.String())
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

// slowReader needs a while for its few bytes.
type slowReader struct{ left int }

func (r *slowReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	r.left--
	time.Sleep(250 * time.Millisecond)
	p[0] = 'x'
	return 1, nil
}

func TestTimeoutsOfRoutesAndServer(t *testing.T) {
	srv, _, _ := startGateway(t, `
admin: {enabled: false}
server: {read_timeout: 1s, write_timeout: 1s}
routes:
  - {path: /long, upstream: UPSTREAM, timeout: 10s}
  - {path: /default, upstream: UPSTREAM}
`, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method == http.MethodGet {
			select {
			case <-r.Context().Done():
			case <-time.After(1500 * time.Millisecond):
			}
		}
	})

	if status, _ := get(t, srv.URL+"/long"); status != http.StatusOK {
		t.Errorf("route timeout above the server's: got %d, want 200", status)
	}
	if status, _ := get(t, srv.URL+"/default"); status != http.StatusGatewayTimeout {
		t.Errorf("route without timeout: got %d, want 504", status)
	}

	resp, err := http.Post(srv.URL+"/long", "text/plain", &slowReader{left: 6})
	if err != nil {
		t.Fatalf("slow upload to /long: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("slow upload to /long: got %d, want 200", resp.StatusCode)
	}

	// By hand, because Go's client may miss an answer that comes before its body is sent.
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(conn, "POST /default HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nabc")
	resp, err = http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("unfinished upload to /default: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Errorf("unfinished upload to /default: got %d, want 408", resp.StatusCode)
	}
}
