package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, path, yaml string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestEnvironmentOverridesNestedKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yaml")
	write(t, path, "auth: {jwt_secret: from-file}\nserver: {port: 8080}\n")
	t.Setenv("GATEWAY_AUTH_JWT_SECRET", "from-env")
	t.Setenv("GATEWAY_ADMIN_API_KEY", "key-from-env") // not in the file at all
	t.Setenv("GATEWAY_SERVER_PORT", "9000")
	t.Setenv("GATEWAY_REDIS_ENABLED", "true")

	m, err := NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := m.Get()
	if cfg.Auth.JWTSecret != "from-env" || cfg.Admin.APIKey != "key-from-env" || cfg.Server.Port != 9000 || !cfg.Redis.Enabled {
		t.Errorf("environment ignored: %+v %+v %+v %+v", cfg.Auth, cfg.Admin, cfg.Server, cfg.Redis)
	}
	if cfg.Server.ReadTimeout != 15*time.Second {
		t.Errorf("default read timeout = %s", cfg.Server.ReadTimeout)
	}
}

func TestUnsafeConfigurationsAreRejected(t *testing.T) {
	for name, yaml := range map[string]string{
		"admin without key":    "admin: {enabled: true}",
		"auth without secret":  "admin: {enabled: false}\nroutes: [{path: /a, upstream: 'http://a', auth_required: true}]",
		"duplicate route":      "admin: {enabled: false}\nroutes: [{path: /a, upstream: 'http://a'}, {path: /a, upstream: 'http://b'}]",
		"misspelled route key": "admin: {enabled: false}\nauth: {jwt_secret: s}\nroutes: [{path: /a, upstream: 'http://a', auth_requird: true}]",
		"misspelled section":   "admin: {enabled: false}\nrate_limits: {enabled: true}",
		"breaker without max":  "admin: {enabled: false}\nroutes: [{path: /a, upstream: 'http://a', circuit_breaker: {enabled: true}}]",
	} {
		path := filepath.Join(t.TempDir(), "c.yaml")
		write(t, path, yaml)
		if _, err := NewManager(path); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestReloadKeepsOldConfigurationOnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yaml")
	write(t, path, "admin: {api_key: k}\nserver: {port: 1111}\n")
	m, err := NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, "admin: {api_key: k}\nserver: {port: 2222}\nroutes: [{path: nope}]\n")
	if err := m.Reload(); err == nil {
		t.Fatal("invalid file accepted")
	}
	if got := m.Get().Server.Port; got != 1111 {
		t.Errorf("port = %d after a failed reload", got)
	}
	write(t, path, "admin: {api_key: k}\nserver: {port: 2222}\nroutes: [{path: /a, upstream: 'http://a', auth_requird: true}]\n")
	if err := m.Reload(); err == nil || !strings.Contains(err.Error(), "auth_requird") {
		t.Errorf("reload with a misspelled key: %v", err)
	}
	write(t, path, "admin: {api_key: k}\nserver: {port: 3333}\n")
	if err := m.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := m.Get().Server.Port; got != 3333 {
		t.Errorf("port = %d after reload", got)
	}
}
