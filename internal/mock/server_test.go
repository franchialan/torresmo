package mock

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestGenerateRoutesJSONNeverEmitsNull(t *testing.T) {
	out, err := GenerateRoutesJSON(&MockDefinition{Routes: []Route{{Method: "get", Path: "/x"}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "null") {
		t.Errorf("routes JSON contains null: %s", out)
	}
	var routes []map[string]any
	if err := json.Unmarshal([]byte(out), &routes); err != nil {
		t.Fatal(err)
	}
	if routes[0]["status"].(float64) != 200 || routes[0]["method"] != "GET" {
		t.Errorf("defaults not applied: %v", routes[0])
	}

	empty, _ := GenerateRoutesJSON(&MockDefinition{})
	if empty != "[]" {
		t.Errorf("no routes = %q, want []", empty)
	}
}

// startMock runs the generated Python server locally, the same script the mock pod runs.
func startMock(t *testing.T, def *MockDefinition) string {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	def.Port = l.Addr().(*net.TCPAddr).Port
	_ = l.Close()

	script := filepath.Join(t.TempDir(), "mock.py")
	if err := os.WriteFile(script, []byte(GeneratePythonServer(def)), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(py, script)
	logs := &strings.Builder{}
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	addr := "127.0.0.1:" + strconv.Itoa(def.Port)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
			return "http://" + addr
		}
	}
	t.Fatalf("mock server did not start: %s", logs)
	return ""
}

func get(t *testing.T, method, url string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

func TestMockServerServesRoutesWithoutHeaders(t *testing.T) {
	base := startMock(t, &MockDefinition{Routes: []Route{
		{Method: "GET", Path: "/health", Response: RouteResponse{Status: 200, Body: `{"ok":true}`}},
		{Method: "POST", Path: "/charge", Response: RouteResponse{Status: 201, Headers: map[string]string{"X-Mock": "yes"}, Body: `{"id":"ch_1"}`}},
	}})

	resp, body := get(t, http.MethodGet, base+"/health")
	if resp.StatusCode != 200 || body != `{"ok":true}` || resp.Header.Get("Content-Type") != "application/json" {
		t.Errorf("GET /health = %d %q (%s), want 200 with JSON body", resp.StatusCode, body, resp.Header.Get("Content-Type"))
	}

	resp, _ = get(t, http.MethodPost, base+"/charge")
	if resp.StatusCode != 201 || resp.Header.Get("X-Mock") != "yes" {
		t.Errorf("POST /charge = %d X-Mock=%q, want 201 with custom header", resp.StatusCode, resp.Header.Get("X-Mock"))
	}

	resp, _ = get(t, http.MethodGet, base+"/missing")
	if resp.StatusCode != 404 {
		t.Errorf("unknown route = %d, want 404", resp.StatusCode)
	}
}

func TestMockServerWithNoRoutesAnswers404(t *testing.T) {
	base := startMock(t, &MockDefinition{})
	if resp, _ := get(t, http.MethodGet, base+"/"); resp.StatusCode != 404 {
		t.Errorf("status = %d, want 404 from a mock without routes", resp.StatusCode)
	}
}
