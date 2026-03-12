package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

const (
	testSecret = "test-secret-key-for-jwt-testing"
	testIssuer = "go-api-gateway-test"
)

func TestValidator_GenerateAndValidateToken(t *testing.T) {
	v := NewValidator(testSecret, testIssuer)

	token, err := v.GenerateToken("user-123", "api-key-456", "read:write", time.Hour)
	if err != nil {
		t.Fatalf("failed to generate token: %v", err)
	}

	if token == "" {
		t.Fatal("generated token should not be empty")
	}

	claims, err := v.ValidateToken(token)
	if err != nil {
		t.Fatalf("failed to validate token: %v", err)
	}

	if claims.Subject != "user-123" {
		t.Errorf("expected subject 'user-123', got %q", claims.Subject)
	}

	if claims.APIKey != "api-key-456" {
		t.Errorf("expected api_key 'api-key-456', got %q", claims.APIKey)
	}

	if claims.Scope != "read:write" {
		t.Errorf("expected scope 'read:write', got %q", claims.Scope)
	}

	if claims.Issuer != testIssuer {
		t.Errorf("expected issuer %q, got %q", testIssuer, claims.Issuer)
	}
}

func TestValidator_ExpiredToken(t *testing.T) {
	v := NewValidator(testSecret, testIssuer)

	// Generate a token that expired 1 hour ago
	token, err := v.GenerateToken("user-123", "key", "read", -time.Hour)
	if err != nil {
		t.Fatalf("failed to generate token: %v", err)
	}

	_, err = v.ValidateToken(token)
	if err == nil {
		t.Error("expected error for expired token, got nil")
	}
}

func TestValidator_InvalidToken(t *testing.T) {
	v := NewValidator(testSecret, testIssuer)

	_, err := v.ValidateToken("invalid.token.string")
	if err == nil {
		t.Error("expected error for invalid token, got nil")
	}
}

func TestValidator_WrongSecret(t *testing.T) {
	v1 := NewValidator("secret-1", testIssuer)
	v2 := NewValidator("secret-2", testIssuer)

	token, _ := v1.GenerateToken("user", "key", "read", time.Hour)

	_, err := v2.ValidateToken(token)
	if err == nil {
		t.Error("expected error when validating with wrong secret")
	}
}

func TestValidator_IssuerMismatch(t *testing.T) {
	generator := NewValidator(testSecret, "issuer-a")
	validator := NewValidator(testSecret, "issuer-b")

	token, _ := generator.GenerateToken("user", "key", "read", time.Hour)

	_, err := validator.ValidateToken(token)
	if err == nil {
		t.Error("expected error for issuer mismatch")
	}
}

func TestExtractToken(t *testing.T) {
	tests := []struct {
		name        string
		authHeader  string
		wantToken   string
		wantErr     bool
	}{
		{
			name:       "valid bearer token",
			authHeader: "Bearer my-jwt-token",
			wantToken:  "my-jwt-token",
			wantErr:    false,
		},
		{
			name:       "case insensitive bearer",
			authHeader: "bearer my-jwt-token",
			wantToken:  "my-jwt-token",
			wantErr:    false,
		},
		{
			name:       "missing header",
			authHeader: "",
			wantErr:    true,
		},
		{
			name:       "no bearer prefix",
			authHeader: "my-jwt-token",
			wantErr:    true,
		},
		{
			name:       "basic auth instead of bearer",
			authHeader: "Basic dXNlcjpwYXNz",
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tt.authHeader != "" {
				req.Header.Set("Authorization", tt.authHeader)
			}

			token, err := ExtractToken(req)
			if (err != nil) != tt.wantErr {
				t.Errorf("ExtractToken() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && token != tt.wantToken {
				t.Errorf("ExtractToken() = %q, want %q", token, tt.wantToken)
			}
		})
	}
}

func TestValidator_Middleware(t *testing.T) {
	v := NewValidator(testSecret, testIssuer)
	token, _ := v.GenerateToken("user-123", "key", "read", time.Hour)

	// Handler that checks claims from context
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, ok := ClaimsFromContext(r.Context())
		if !ok {
			t.Error("expected claims in context")
			http.Error(w, "no claims", http.StatusInternalServerError)
			return
		}
		if claims.Subject != "user-123" {
			t.Errorf("expected subject 'user-123', got %q", claims.Subject)
		}
		w.WriteHeader(http.StatusOK)
	})

	handler := v.Middleware(inner)

	t.Run("valid token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/protected", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d", rec.Code)
		}
	})

	t.Run("missing token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/protected", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected status 401, got %d", rec.Code)
		}
	})

	t.Run("invalid token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/protected", nil)
		req.Header.Set("Authorization", "Bearer invalid-token")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected status 401, got %d", rec.Code)
		}
	})
}
