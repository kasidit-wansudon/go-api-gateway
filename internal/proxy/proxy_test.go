package proxy

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/kasidit-wansudon/go-api-gateway/internal/auth"
	"github.com/kasidit-wansudon/go-api-gateway/internal/config"
)

func newUpstream(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

func newRouter(t *testing.T, opts Options, routes ...config.RouteConfig) *Router {
	t.Helper()
	r := NewRouter(zerolog.Nop(), opts)
	if err := r.LoadRoutes(routes); err != nil {
		t.Fatal(err)
	}
	return r
}

func do(r http.Handler, method, target string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestGetRoute(t *testing.T) {
	r := newRouter(t, Options{},
		config.RouteConfig{Path: "/users", Upstream: "http://a"},
		config.RouteConfig{Path: "/users/admin", Upstream: "http://b"},
	)
	tests := map[string]string{
		"/users":              "/users",
		"/users/1":            "/users",
		"/users/admin/x":      "/users/admin",
		"/users/administrate": "/users",
		"/users-export":       "",
		"/":                   "",
	}
	for path, want := range tests {
		got := ""
		if route, ok := r.GetRoute(path); ok {
			got = route.Config.Path
		}
		if got != want {
			t.Errorf("GetRoute(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestForwardedRequest(t *testing.T) {
	var seen *http.Request
	up := newUpstream(t, func(_ http.ResponseWriter, r *http.Request) { seen = r })
	route := config.RouteConfig{Path: "/api/users", Upstream: up + "/v2", StripPrefix: true, Methods: []string{"GET"}}

	r := newRouter(t, Options{}, route)
	forwarded := []string{"X-Forwarded-For", "6.6.6.6", "X-Forwarded-Proto", "https", "X-Forwarded-Host", "shop.example"}
	if rec := do(r, "GET", "/api/users/a%2Fb?x=1", forwarded...); rec.Code != 200 {
		t.Fatalf("got %d", rec.Code)
	}
	if got := seen.URL.EscapedPath() + "?" + seen.URL.RawQuery; got != "/v2/a%2Fb?x=1" {
		t.Errorf("upstream path = %q", got)
	}
	if got := seen.Header.Get("X-Forwarded-For"); got != "192.0.2.1" {
		t.Errorf("forged X-Forwarded-For passed on: %q", got)
	}
	if host, proto := seen.Header.Get("X-Forwarded-Host"), seen.Header.Get("X-Forwarded-Proto"); host != "example.com" || proto != "http" {
		t.Errorf("forged headers passed on: X-Forwarded-Host %q, X-Forwarded-Proto %q", host, proto)
	}

	trusting := newRouter(t, Options{TrustForwardedFor: true}, route)
	do(trusting, "GET", "/api/users", forwarded...)
	if got := seen.Header.Get("X-Forwarded-For"); got != "6.6.6.6, 192.0.2.1" {
		t.Errorf("trusted X-Forwarded-For = %q", got)
	}
	if host, proto := seen.Header.Get("X-Forwarded-Host"), seen.Header.Get("X-Forwarded-Proto"); host != "shop.example" || proto != "https" {
		t.Errorf("trusted X-Forwarded-Host = %q, X-Forwarded-Proto = %q", host, proto)
	}
	do(trusting, "GET", "/api/users")
	if host, proto := seen.Header.Get("X-Forwarded-Host"), seen.Header.Get("X-Forwarded-Proto"); host != "example.com" || proto != "http" {
		t.Errorf("without headers: X-Forwarded-Host = %q, X-Forwarded-Proto = %q", host, proto)
	}

	if rec := do(r, "DELETE", "/api/users/1"); rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET" {
		t.Errorf("DELETE: got %d, Allow %q", rec.Code, rec.Header().Get("Allow"))
	}
	if rec := do(r, "GET", "/other"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown path: got %d, want 404", rec.Code)
	}
}

func TestProtectedRouteIsNotReachedThroughUntidyPaths(t *testing.T) {
	var seen []string
	up := newUpstream(t, func(_ http.ResponseWriter, r *http.Request) { seen = append(seen, r.URL.EscapedPath()) })
	r := newRouter(t, Options{Validator: auth.NewValidator("secret", "")},
		config.RouteConfig{Path: "/files", Upstream: up, StripPrefix: true},
		config.RouteConfig{Path: "/files/secret", Upstream: up + "/secret", StripPrefix: true, AuthRequired: true},
	)
	for _, path := range []string{
		"/files/x/../secret/a",
		"/files/../files/secret",
		"/files/%2e%2e/files/secret",
		"/files/x%2F..%2Fsecret",
		"/files/./secret/a",
		"/files/%2e/secret/",
		"/files//secret/a",
		"/files///secret/",
		"/files/..",
		// Java servers drop what follows a semicolon, Windows servers read \ as /.
		"/files/..;/files/secret",
		"/files/x/..;a=1/secret",
		"/files/secret;a=1/b",
		"/files/;/secret",
		"/files/x%5C..%5Csecret",
		"/files/%5Csecret",
	} {
		if rec := do(r, "GET", path); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", path, rec.Code)
		}
	}
	if len(seen) != 0 {
		t.Fatalf("upstream was reached with %q", seen)
	}

	// Dots inside names, doubled slashes and semicolons that stay on their route are fine.
	for _, path := range []string{"/files/a..b/.c/", "/files/http://x/y", "/files/a//", "/files/a;v=1/b"} {
		if rec := do(r, "GET", path); rec.Code != http.StatusOK {
			t.Errorf("%s: got %d, want 200", path, rec.Code)
		}
	}
	if len(seen) != 4 || seen[0] != "/a..b/.c/" || seen[1] != "/http://x/y" || seen[2] != "/a//" || seen[3] != "/a;v=1/b" {
		t.Errorf("upstream saw %q", seen)
	}
}

func TestRouteRateLimit(t *testing.T) {
	up := newUpstream(t, func(http.ResponseWriter, *http.Request) {})
	v := auth.NewValidator("secret", "")
	rule := config.RateLimitRule{Enabled: true, Rate: 1, Burst: 1, Window: time.Hour}
	r := newRouter(t, Options{Validator: v},
		config.RouteConfig{Path: "/open", Upstream: up, RateLimit: rule},
		config.RouteConfig{Path: "/mine", Upstream: up, RateLimit: rule, AuthRequired: true},
	)

	if a, b := do(r, "GET", "/open").Code, do(r, "GET", "/open").Code; a != 200 || b != 429 {
		t.Errorf("same address: got %d, %d", a, b)
	}

	// Users behind one address have their own limits.
	for _, user := range []string{"alice", "bob"} {
		token, err := v.GenerateToken(user, "", "", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		a := do(r, "GET", "/mine", "Authorization", "Bearer "+token).Code
		b := do(r, "GET", "/mine", "Authorization", "Bearer "+token).Code
		if a != 200 || b != 429 {
			t.Errorf("%s: got %d, %d", user, a, b)
		}
	}
}

func TestCircuitBreakerStopsCallingFailingUpstream(t *testing.T) {
	calls, healthy := 0, false
	up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if !healthy {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "details")
		}
	})
	r := newRouter(t, Options{}, config.RouteConfig{
		Path: "/a", Upstream: up,
		CircuitBreaker: config.CircuitConfig{Enabled: true, MaxFailures: 2, ResetTimeout: 100 * time.Millisecond},
	})

	for i := 0; i < 2; i++ {
		if rec := do(r, "GET", "/a"); rec.Code != 500 || rec.Body.String() != "details" {
			t.Errorf("upstream answer was changed: %d %q", rec.Code, rec.Body)
		}
	}
	rec := do(r, "GET", "/a")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" {
		t.Errorf("open circuit: got %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	if calls != 2 {
		t.Errorf("upstream called %d times, want 2", calls)
	}

	healthy = true
	time.Sleep(120 * time.Millisecond)
	for i := 0; i < 2; i++ {
		if rec := do(r, "GET", "/a"); rec.Code != 200 {
			t.Errorf("after recovery: got %d", rec.Code)
		}
	}
}

// sendRaw writes a request by hand and returns the status of the answer.
func sendRaw(t *testing.T, addr, head string, body func(net.Conn)) int {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, head+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	go body(conn)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Errorf("no answer: %v", err)
		return 0
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

func TestBadUploadsDoNotOpenTheCircuit(t *testing.T) {
	up := newUpstream(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/slow" {
			time.Sleep(120 * time.Millisecond)
		}
	})
	r := newRouter(t, Options{}, config.RouteConfig{
		Path: "/a", Upstream: up, Timeout: 400 * time.Millisecond,
		CircuitBreaker: config.CircuitConfig{Enabled: true, MaxFailures: 3, ResetTimeout: time.Minute},
	}, config.RouteConfig{
		Path: "/slow", Upstream: up, Timeout: 400 * time.Millisecond,
		CircuitBreaker: config.CircuitConfig{Enabled: true, MaxFailures: 1, ResetTimeout: time.Minute},
	})
	srv := httptest.NewServer(r)
	defer srv.Close()
	addr := srv.Listener.Addr().String()

	for i := 0; i < 3; i++ {
		got := sendRaw(t, addr, "POST /a HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked", func(c net.Conn) {
			_, _ = io.WriteString(c, "ZZZ\r\n")
		})
		if got != http.StatusBadRequest {
			t.Errorf("invalid chunk: got %d, want 400", got)
		}
		got = sendRaw(t, addr, "POST /a HTTP/1.1\r\nHost: x\r\nContent-Length: 1000", func(c net.Conn) {
			for {
				if _, err := io.WriteString(c, "x"); err != nil {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
		if got != http.StatusRequestTimeout {
			t.Errorf("slow body: got %d, want 408", got)
		}
	}

	// A body that is complete just before the timeout leaves the upstream no time.
	got := sendRaw(t, addr, "POST /slow HTTP/1.1\r\nHost: x\r\nContent-Length: 1", func(c net.Conn) {
		time.Sleep(350 * time.Millisecond)
		_, _ = io.WriteString(c, "x")
	})
	if got != http.StatusRequestTimeout {
		t.Errorf("late body: got %d, want 408", got)
	}
	resp, err := http.Post(srv.URL+"/a", "text/plain", strings.NewReader("hello"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("a normal request after bad ones: got %d, want 200", resp.StatusCode)
	}
}

func TestUpstreamThatHangsAfterAnUploadOpensTheCircuit(t *testing.T) {
	release := make(chan struct{})
	up := newUpstream(t, func(http.ResponseWriter, *http.Request) { <-release })
	defer close(release)
	r := newRouter(t, Options{}, config.RouteConfig{
		Path: "/a", Upstream: up, Timeout: 400 * time.Millisecond,
		CircuitBreaker: config.CircuitConfig{Enabled: true, MaxFailures: 1, ResetTimeout: time.Minute},
	})
	srv := httptest.NewServer(r)
	defer srv.Close()
	for _, want := range []int{http.StatusGatewayTimeout, http.StatusServiceUnavailable} {
		// Small enough to be read by the gateway completely: only the upstream is slow.
		resp, err := http.Post(srv.URL+"/a", "text/plain", strings.NewReader("hello"))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("got %d, want %d", resp.StatusCode, want)
		}
	}
}

func TestRouteTimeout(t *testing.T) {
	up := newUpstream(t, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	r := newRouter(t, Options{}, config.RouteConfig{Path: "/slow", Upstream: up, Timeout: 50 * time.Millisecond})
	if rec := do(r, "GET", "/slow"); rec.Code != http.StatusGatewayTimeout {
		t.Errorf("got %d, want 504", rec.Code)
	}
}

func TestDefaultTimeout(t *testing.T) {
	for write, want := range map[time.Duration]time.Duration{
		0:                30 * time.Second,
		time.Second:      900 * time.Millisecond,
		15 * time.Second: 14 * time.Second,
		90 * time.Second: 89 * time.Second,
	} {
		if got := NewRouter(zerolog.Nop(), Options{WriteTimeout: write}).defaultTimeout(); got != want {
			t.Errorf("write timeout %s: got %s, want %s", write, got, want)
		}
	}
}

func TestInvalidRoutesAreRejected(t *testing.T) {
	r := newRouter(t, Options{Validator: auth.NewValidator("", "")})
	for name, cfg := range map[string]config.RouteConfig{
		"auth without a secret": {Path: "/a", Upstream: "http://a", AuthRequired: true},
		"no scheme":             {Path: "/a", Upstream: "localhost:8001"},
		"relative path":         {Path: "a", Upstream: "http://a"},
		"rate zero":             {Path: "/a", Upstream: "http://a", RateLimit: config.RateLimitRule{Enabled: true}},
	} {
		if err := r.AddRoute(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoadRoutesReplacesAndKeepsState(t *testing.T) {
	limited := config.RouteConfig{Path: "/keep", Upstream: newUpstream(t, func(http.ResponseWriter, *http.Request) {}),
		RateLimit: config.RateLimitRule{Enabled: true, Rate: 1, Burst: 1, Window: time.Hour}}
	r := newRouter(t, Options{}, limited, config.RouteConfig{Path: "/gone", Upstream: "http://a"})
	do(r, "GET", "/keep")

	if err := r.LoadRoutes([]config.RouteConfig{limited, {Path: "bad"}}); err == nil {
		t.Fatal("invalid route accepted")
	}
	if len(r.ListRoutes()) != 2 {
		t.Fatal("a failed reload changed the routes")
	}

	if err := r.LoadRoutes([]config.RouteConfig{limited}); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.GetRoute("/gone"); ok {
		t.Error("route deleted from the file is still served")
	}
	if rec := do(r, "GET", "/keep"); rec.Code != 429 {
		t.Errorf("reload reset the rate limit: got %d", rec.Code)
	}
}
