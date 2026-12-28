package dashboard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// These tests pin the dashboard's behaviour when there is no cluster selected
// (s.cluster == ""). Workflows (and anything that does not need a cluster)
// must work; endpoints that need one return 409 with a clear hint instead of
// letting the cluster manager return a confusing "cluster not found" error.

func serveTest(t *testing.T, handler func(*Server, http.ResponseWriter, *http.Request), method, path string) *httptest.ResponseRecorder {
	t.Helper()
	s := &Server{cluster: ""} // no cluster selected, no deps set
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, nil)
	handler(s, rec, req)
	return rec
}

func TestNoCluster_PodsReturns409WithHint(t *testing.T) {
	rec := serveTest(t, (*Server).handlePods, http.MethodGet, "/api/pods")
	if rec.Code != http.StatusConflict {
		t.Fatalf("code=%d, want 409", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "no cluster selected") {
		t.Fatalf("body=%q, want a 'no cluster selected' hint", rec.Body.String())
	}
}

func TestNoCluster_NodesReturns409(t *testing.T) {
	rec := serveTest(t, (*Server).handleNodes, http.MethodGet, "/api/nodes")
	if rec.Code != http.StatusConflict {
		t.Fatalf("nodes code=%d, want 409", rec.Code)
	}
}

func TestNoCluster_ServicesReturns409(t *testing.T) {
	rec := serveTest(t, (*Server).handleServices, http.MethodGet, "/api/services")
	if rec.Code != http.StatusConflict {
		t.Fatalf("services code=%d, want 409", rec.Code)
	}
}

func TestNoCluster_DeploymentsReturns409(t *testing.T) {
	rec := serveTest(t, (*Server).handleDeployments, http.MethodGet, "/api/deployments")
	if rec.Code != http.StatusConflict {
		t.Fatalf("deployments code=%d, want 409", rec.Code)
	}
}

func TestNoCluster_NamespacesReturns409(t *testing.T) {
	rec := serveTest(t, (*Server).handleNamespaces, http.MethodGet, "/api/namespaces")
	if rec.Code != http.StatusConflict {
		t.Fatalf("namespaces code=%d, want 409", rec.Code)
	}
}

func TestNoCluster_EventsReturns409(t *testing.T) {
	rec := serveTest(t, (*Server).handleEvents, http.MethodGet, "/api/events")
	if rec.Code != http.StatusConflict {
		t.Fatalf("events code=%d, want 409", rec.Code)
	}
}

func TestNoCluster_AddonsReturns409(t *testing.T) {
	rec := serveTest(t, (*Server).handleAddons, http.MethodGet, "/api/addons")
	if rec.Code != http.StatusConflict {
		t.Fatalf("addons code=%d, want 409", rec.Code)
	}
}

func TestNoCluster_ClusterInfoReturns409WithEmptyPayload(t *testing.T) {
	rec := serveTest(t, (*Server).handleCluster, http.MethodGet, "/api/cluster")
	if rec.Code != http.StatusConflict {
		t.Fatalf("cluster code=%d, want 409", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "no cluster selected") {
		t.Fatalf("cluster body=%q, want a hint", rec.Body.String())
	}
}

func TestNoCluster_ErrorBodyIsJSON(t *testing.T) {
	rec := serveTest(t, (*Server).handlePods, http.MethodGet, "/api/pods")
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("response is not JSON: %v (body=%q)", err, rec.Body.String())
	}
	if payload.Error == "" {
		t.Fatalf("missing error field in %q", rec.Body.String())
	}
}
