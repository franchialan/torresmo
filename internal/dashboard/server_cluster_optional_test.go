package dashboard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/torresmo-dev/torresmo/internal/cluster"
	"github.com/torresmo-dev/torresmo/internal/orchestrator"
	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"
	"github.com/torresmo-dev/torresmo/internal/storage/sqlite"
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


// Overview must succeed without a cluster: it is what the web panel polls
// every refresh, and workflow-only users would see a disconnected dashboard
// if it failed. Cluster-scoped fields are left empty; workflows and
// pipelines are populated from the store. This test uses a store stub
// instead of the real sqlite store to keep the test self-contained.
type workflowOnlyStore struct {
	storage.Store
	runs  []storage.WorkflowRunRecord
	pipes []storage.PipelineRunRecord
}

func (w *workflowOnlyStore) ListWorkflowRuns(_ context.Context, _ int) ([]storage.WorkflowRunRecord, error) {
	return w.runs, nil
}
func (w *workflowOnlyStore) ListPipelineRuns(_ context.Context, _ int) ([]storage.PipelineRunRecord, error) {
	return w.pipes, nil
}

func TestNoCluster_OverviewReturnsWorkflowsAndPipelines(t *testing.T) {
	store := &workflowOnlyStore{
		runs:  []storage.WorkflowRunRecord{{ID: "wf-1", WorkflowFile: "ci.yml", Status: "success"}},
		pipes: []storage.PipelineRunRecord{{ID: "pl-1", Status: "success"}},
	}
	s := &Server{cluster: "", store: store}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	s.handleOverview(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("overview without cluster: code=%d, want 200\n%s", rec.Code, rec.Body)
	}
	var resp struct {
		Cluster   *struct{}       `json:"cluster"`
		Pods      []struct{}      `json:"pods"`
		Workflows []struct{ ID string } `json:"workflows"`
		Pipelines []struct{ ID string } `json:"pipelines"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("overview is not JSON: %v (%s)", err, rec.Body)
	}
	if resp.Cluster != nil {
		t.Errorf("cluster = %+v, want null", resp.Cluster)
	}
	if len(resp.Pods) != 0 {
		t.Errorf("pods = %v, want empty (no cluster)", resp.Pods)
	}
	if len(resp.Workflows) != 1 || resp.Workflows[0].ID != "wf-1" {
		t.Errorf("workflows = %+v, want the stub run", resp.Workflows)
	}
	if len(resp.Pipelines) != 1 || resp.Pipelines[0].ID != "pl-1" {
		t.Errorf("pipelines = %+v, want the stub run", resp.Pipelines)
	}
}

// --- Clusters list ---

// seedCluster creates a cluster and installs an addon so the dashboard has
// something meaningful to list. It returns a Server configured to view it.
func seedTwoClusters(t *testing.T) *Server {
	t.Helper()
	rt := runtime.NewMockRuntime()
	store, err := sqlite.New(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	mgr := cluster.NewManager(rt, store)
	if err := mgr.CreateCluster(context.Background(), "dev", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := mgr.CreateCluster(context.Background(), "ci", "light", ""); err != nil {
		t.Fatal(err)
	}
	return &Server{cluster: "dev", clusterMgr: mgr, orch: orchestrator.New(rt, store), store: store}
}

func TestClustersListMarksTheActiveOne(t *testing.T) {
	s := seedTwoClusters(t)

	rec := httptest.NewRecorder()
	s.handleClusters(rec, httptest.NewRequest(http.MethodGet, "/api/clusters", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d, want 200\n%s", rec.Code, rec.Body)
	}
	var cs []ClusterInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &cs); err != nil {
		t.Fatalf("not JSON: %v (%s)", err, rec.Body)
	}
	if len(cs) != 2 {
		t.Fatalf("got %d clusters, want 2", len(cs))
	}
	byName := map[string]ClusterInfo{cs[0].Name: cs[0], cs[1].Name: cs[1]}
	if !byName["dev"].Active {
		t.Error("dev is the dashboard's cluster and must be marked active")
	}
	if byName["ci"].Active {
		t.Error("ci must not be marked active")
	}
	if byName["ci"].Profile != "light" {
		t.Errorf("ci profile = %q, want light (so the UI can show it)", byName["ci"].Profile)
	}
	// omitempty keeps the active field out for inactive clusters, which the
	// UI reads as a falsy value. We check the raw JSON because unmarshaling
	// into ClusterInfo would default to false either way.
	if raw := rec.Body.String(); !strings.Contains(raw, `"name":"dev"`) || !strings.Contains(raw, `"active":true`) {
		t.Errorf("active missing from the dev entry in %q", raw)
	}
	if strings.Count(rec.Body.String(), `"active":`) != 1 {
		t.Errorf("active appears %d times in %q; want 1 (only the selected cluster)", strings.Count(rec.Body.String(), `"active":`), rec.Body.String())
	}
}

func TestClustersListWorksWithoutASelectedCluster(t *testing.T) {
	s := seedTwoClusters(t)
	s.cluster = "" // workflow-only mode, used by `torresmo dashboard` with no cluster

	rec := httptest.NewRecorder()
	s.handleClusters(rec, httptest.NewRequest(http.MethodGet, "/api/clusters", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d, want 200: /api/clusters is global and must work without a selected cluster", rec.Code)
	}
	var cs []ClusterInfo
	_ = json.Unmarshal(rec.Body.Bytes(), &cs)
	for _, c := range cs {
		if c.Active {
			t.Errorf("no cluster must be active in workflow-only mode, got %q", c.Name)
		}
	}
}

func TestOverviewIncludesTheClusterList(t *testing.T) {
	s := seedTwoClusters(t)

	rec := httptest.NewRecorder()
	s.handleOverview(rec, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("overview code=%d\n%s", rec.Code, rec.Body)
	}
	var resp OverviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if len(resp.Clusters) != 2 {
		t.Fatalf("overview.clusters = %d, want 2 (the list drives the UI card)", len(resp.Clusters))
	}
	active := 0
	for _, c := range resp.Clusters {
		if c.Active {
			active++
		}
	}
	if active != 1 {
		t.Errorf("active clusters in overview = %d, want 1", active)
	}
}
