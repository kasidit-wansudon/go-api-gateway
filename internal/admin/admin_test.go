package admin

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/kasidit-wansudon/go-api-gateway/internal/auth"
	"github.com/kasidit-wansudon/go-api-gateway/internal/config"
	"github.com/kasidit-wansudon/go-api-gateway/internal/proxy"
)

func newAdmin(t *testing.T, key string) (http.Handler, *proxy.Router, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte("admin: {api_key: k}\nroutes: [{path: /file, upstream: 'http://a'}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr, err := config.NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	router := proxy.NewRouter(zerolog.Nop(), proxy.Options{Validator: auth.NewValidator("s", "")})
	if err := router.LoadRoutes(mgr.Get().Routes); err != nil {
		t.Fatal(err)
	}
	return NewServer(router, mgr, key, zerolog.Nop()).Handler(), router, path
}

func call(h http.Handler, method, target, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestKeyIsRequired(t *testing.T) {
	h, _, _ := newAdmin(t, "k")
	for _, key := range []string{"", "wrong"} {
		if rec := call(h, "GET", "/api/v1/routes", key, ""); rec.Code != 401 {
			t.Errorf("key %q: got %d", key, rec.Code)
		}
	}
	for _, probe := range []string{"/health", "/ready"} {
		if rec := call(h, "GET", probe, "", ""); rec.Code != 200 {
			t.Errorf("%s: got %d", probe, rec.Code)
		}
	}

	open, _, _ := newAdmin(t, "")
	if rec := call(open, "GET", "/api/v1/routes", "", ""); rec.Code != 401 {
		t.Errorf("an empty key opened the API: %d", rec.Code)
	}
}

func TestAddListAndRemoveRoute(t *testing.T) {
	h, router, path := newAdmin(t, "k")

	body := `{"path":"/pay","upstream":"http://pay:1","auth_required":true,"timeout":"10s",
		"rate_limit":{"enabled":true,"rate":5,"burst":2,"window":"1m"},
		"circuit_breaker":{"enabled":true,"max_failures":3,"reset_timeout":"30s"}}`
	if rec := call(h, "POST", "/api/v1/routes", "k", body); rec.Code != 201 {
		t.Fatalf("add: %d %s", rec.Code, rec.Body)
	}
	route, ok := router.GetRoute("/pay")
	if !ok || !route.Config.AuthRequired || route.Config.RateLimit.Burst != 2 || route.Config.CircuitBreaker.MaxFailures != 3 {
		t.Fatalf("rules of the route were lost: %+v", route)
	}
	if got := call(h, "GET", "/api/v1/routes", "k", "").Body.String(); !strings.Contains(got, `"timeout":"10s"`) || !strings.Contains(got, `"count":2`) {
		t.Errorf("list = %s", got)
	}

	for name, bad := range map[string]string{
		"typing error": `{"path":"/x","upstream":"http://x","auth_requird":true}`,
		"no upstream":  `{"path":"/x"}`,
		"bad upstream": `{"path":"/x","upstream":"x:1"}`,
	} {
		if rec := call(h, "POST", "/api/v1/routes", "k", bad); rec.Code != 400 {
			t.Errorf("%s: got %d", name, rec.Code)
		}
	}

	if rec := call(h, "DELETE", "/api/v1/routes/file", "k", ""); rec.Code != 200 {
		t.Errorf("remove: %d", rec.Code)
	}
	if rec := call(h, "DELETE", "/api/v1/routes/file", "k", ""); rec.Code != 404 {
		t.Errorf("remove twice: %d", rec.Code)
	}

	// Reload brings the file back: /file returns, /pay goes.
	if rec := call(h, "POST", "/api/v1/config/reload", "k", ""); rec.Code != 200 {
		t.Fatalf("reload: %d %s", rec.Code, rec.Body)
	}
	if got := router.ListRoutes(); len(got) != 1 || got[0].Path != "/file" {
		t.Errorf("routes after reload: %+v", got)
	}

	if err := os.WriteFile(path, []byte("admin: {api_key: k}\nroutes: [{path: broken}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := call(h, "POST", "/api/v1/config/reload", "k", ""); rec.Code != 500 || len(router.ListRoutes()) != 1 {
		t.Errorf("broken file: got %d, routes %+v", rec.Code, router.ListRoutes())
	}
}
