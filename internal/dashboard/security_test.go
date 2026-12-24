package dashboard

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func protectedRecorder(t *testing.T, loopbackOnly bool, req *http.Request) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	reached := false
	h := protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	}), loopbackOnly)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, reached
}

func execRequest(host, origin, contentType string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "http://"+host+"/api/pods/default/web/exec", strings.NewReader(`{"command":"id"}`))
	r.Host = host
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	return r
}

func TestProtect_DashboardOwnExecIsAllowed(t *testing.T) {
	for _, host := range []string{"localhost:9876", "127.0.0.1:9876", "[::1]:9876"} {
		rec, reached := protectedRecorder(t, true, execRequest(host, "http://"+host, "application/json"))
		if !reached || rec.Code != http.StatusOK {
			t.Errorf("%s: code=%d reached=%v, want the dashboard's own request to pass", host, rec.Code, reached)
		}
	}
}

func TestProtect_ExecWithoutOriginFromCLIToolsIsAllowed(t *testing.T) {
	// Non-browser clients (curl) send no Origin; they already run on the machine.
	rec, reached := protectedRecorder(t, true, execRequest("localhost:9876", "", "application/json; charset=utf-8"))
	if !reached {
		t.Errorf("code=%d, want same-machine clients without Origin to pass", rec.Code)
	}
}

func TestProtect_CrossSiteExecIsRejected(t *testing.T) {
	for _, origin := range []string{"https://evil.example", "http://localhost:3000", "null", "file://"} {
		rec, reached := protectedRecorder(t, true, execRequest("localhost:9876", origin, "application/json"))
		if reached || rec.Code != http.StatusForbidden {
			t.Errorf("origin %q: code=%d reached=%v, want 403 without reaching the handler", origin, rec.Code, reached)
		}
	}
}

func TestProtect_NonJSONMutationIsRejected(t *testing.T) {
	// text/plain and form posts are "simple" requests a foreign page can send without a preflight.
	for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x"} {
		rec, reached := protectedRecorder(t, true, execRequest("localhost:9876", "", ct))
		if reached || rec.Code != http.StatusUnsupportedMediaType {
			t.Errorf("content type %q: code=%d reached=%v, want 415 without reaching the handler", ct, rec.Code, reached)
		}
	}
}

func TestProtect_DNSRebindingHostIsRejected(t *testing.T) {
	get := httptest.NewRequest(http.MethodGet, "http://attacker.example:9876/api/pods", nil)
	get.Host = "attacker.example:9876"
	rec, reached := protectedRecorder(t, true, get)
	if reached || rec.Code != http.StatusForbidden {
		t.Errorf("code=%d reached=%v, want 403 for a non-loopback Host when bound to loopback", rec.Code, reached)
	}
}

func TestProtect_NonLoopbackBindAcceptsAnyHostButKeepsMutationChecks(t *testing.T) {
	get := httptest.NewRequest(http.MethodGet, "http://10.0.0.5:9876/api/pods", nil)
	get.Host = "10.0.0.5:9876"
	if _, reached := protectedRecorder(t, false, get); !reached {
		t.Error("GET should pass when explicitly bound to a non-loopback address")
	}
	rec, reached := protectedRecorder(t, false, execRequest("10.0.0.5:9876", "https://evil.example", "application/json"))
	if reached || rec.Code != http.StatusForbidden {
		t.Errorf("code=%d reached=%v, want cross-origin exec rejected even on a non-loopback bind", rec.Code, reached)
	}
}

func TestIsLoopbackHost(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1": true, "localhost": true, "LOCALHOST": true, "::1": true, "[::1]": true, "127.1.2.3": true,
		"0.0.0.0": false, "": false, "10.0.0.5": false, "localhost.evil.example": false, "::": false,
	}
	for host, want := range cases {
		if got := IsLoopbackHost(host); got != want {
			t.Errorf("IsLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestResponsesCarryNoCORSHeader(t *testing.T) {
	s := &Server{}
	rec := httptest.NewRecorder()
	s.writeJSON(rec, map[string]string{"ok": "1"})
	if v := rec.Header().Get("Access-Control-Allow-Origin"); v != "" {
		t.Errorf("Access-Control-Allow-Origin = %q, want none (the UI is same-origin)", v)
	}
}
