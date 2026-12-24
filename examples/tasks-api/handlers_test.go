package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// These run without any dependency; integration_test.go covers the rest.

func TestWritesNeedTheToken(t *testing.T) {
	a := &App{apiToken: "s3cret"}
	h := a.Routes()
	for _, auth := range []string{"", "Bearer wrong", "s3cret"} {
		req := httptest.NewRequest(http.MethodPost, "/tasks", strings.NewReader(`{"title":"x"}`))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("Authorization %q: status %d, want 401", auth, rec.Code)
		}
	}
}

func TestInvalidInputIsRejectedBeforeTouchingDependencies(t *testing.T) {
	a := &App{apiToken: "s3cret"}
	h := a.Routes()
	cases := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/tasks/abc", ""},
		{http.MethodGet, "/tasks/0", ""},
		{http.MethodPost, "/tasks", `{"title":"  "}`},
		{http.MethodPost, "/tasks", `not json`},
		{http.MethodPatch, "/tasks/1", `{}`},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		req.Header.Set("Authorization", "Bearer s3cret")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s %s %q: status %d, want 400", c.method, c.path, c.body, rec.Code)
		}
	}
}
