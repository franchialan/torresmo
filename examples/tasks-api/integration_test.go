//go:build integration

package main

// Integration tests against real Postgres, Redis, S3 (LocalStack) and Vault,
// provided by the Torresmo environment in torresmo-env.yaml:
//
//	./torresmo.sh test
//
// The script exposes the services on localhost (torresmo proxy --auto) and
// sets the variables LoadConfig reads.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type testEnv struct {
	t   *testing.T
	app *App
	srv *httptest.Server
}

func setup(t *testing.T) *testEnv {
	t.Helper()
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	app, err := NewApp(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connecting to the environment: %v\n(start it with ./torresmo.sh up, then run ./torresmo.sh test)", err)
	}
	srv := httptest.NewServer(app.Routes())
	t.Cleanup(func() { srv.Close(); app.Close() })
	return &testEnv{t: t, app: app, srv: srv}
}

// do sends a request; token is added for writes when auth is true.
func (e *testEnv) do(method, path string, body []byte, auth bool) *http.Response {
	e.t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+e.app.apiToken)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func decode[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	var v T
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func (e *testEnv) createTask(title string) Task {
	e.t.Helper()
	resp := e.do(http.MethodPost, "/tasks", []byte(fmt.Sprintf(`{"title":%q}`, title)), true)
	if resp.StatusCode != http.StatusCreated {
		e.t.Fatalf("create: status %d", resp.StatusCode)
	}
	return decode[Task](e.t, resp)
}

func TestHealthReportsEveryDependency(t *testing.T) {
	e := setup(t)
	resp := e.do(http.MethodGet, "/healthz", nil, false)
	status := decode[map[string]string](t, resp)
	for _, dep := range []string{"postgres", "redis", "s3", "vault"} {
		if status[dep] != "ok" {
			t.Errorf("%s: %q", dep, status[dep])
		}
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status %d, want 200", resp.StatusCode)
	}
}

func TestTheTokenComesFromVault(t *testing.T) {
	e := setup(t)
	if e.app.apiToken == "" {
		t.Fatal("no token was read from Vault")
	}
	if resp := e.do(http.MethodPost, "/tasks", []byte(`{"title":"x"}`), false); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("write without the token: status %d, want 401", resp.StatusCode)
	}
}

func TestReadsAreCachedInRedisAndWritesInvalidate(t *testing.T) {
	e := setup(t)
	task := e.createTask("write the example")
	path := fmt.Sprintf("/tasks/%d", task.ID)

	if got := e.do(http.MethodGet, path, nil, false).Header.Get("X-Cache"); got != "MISS" {
		t.Errorf("first read: X-Cache %q, want MISS", got)
	}
	if n, err := e.app.cache.Exists(context.Background(), cacheKey(task.ID)).Result(); err != nil || n != 1 {
		t.Errorf("task not in Redis after a read (exists=%d, err=%v)", n, err)
	}
	resp := e.do(http.MethodGet, path, nil, false)
	if got := resp.Header.Get("X-Cache"); got != "HIT" {
		t.Errorf("second read: X-Cache %q, want HIT", got)
	}
	if got := decode[Task](t, resp); got.Title != task.Title {
		t.Errorf("cached task = %+v", got)
	}

	if resp := e.do(http.MethodPatch, path, []byte(`{"done":true}`), true); resp.StatusCode != http.StatusOK {
		t.Fatalf("update: status %d", resp.StatusCode)
	}
	resp = e.do(http.MethodGet, path, nil, false)
	if got := resp.Header.Get("X-Cache"); got != "MISS" {
		t.Errorf("read after update: X-Cache %q, want MISS (the update must invalidate)", got)
	}
	if got := decode[Task](t, resp); !got.Done {
		t.Error("the update was not persisted in Postgres")
	}
}

func TestAttachmentsAreStoredInS3(t *testing.T) {
	e := setup(t)
	task := e.createTask("with attachment")
	path := fmt.Sprintf("/tasks/%d/attachment", task.ID)
	content := []byte("hello from torresmo")

	if resp := e.do(http.MethodGet, path, nil, false); resp.StatusCode != http.StatusNotFound {
		t.Errorf("before upload: status %d, want 404", resp.StatusCode)
	}
	if resp := e.do(http.MethodPut, path, content, true); resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload: status %d", resp.StatusCode)
	}

	obj, err := e.app.s3.HeadObject(context.Background(), &s3.HeadObjectInput{
		Bucket: aws.String(e.app.bucket), Key: aws.String(attachmentKey(task.ID)),
	})
	if err != nil {
		t.Fatalf("object not in S3: %v", err)
	}
	if aws.ToInt64(obj.ContentLength) != int64(len(content)) {
		t.Errorf("object size %d, want %d", aws.ToInt64(obj.ContentLength), len(content))
	}

	resp := e.do(http.MethodGet, path, nil, false)
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(got, content) {
		t.Errorf("download: status %d, body %q", resp.StatusCode, got)
	}
}

func TestMissingTasks(t *testing.T) {
	e := setup(t)
	if resp := e.do(http.MethodGet, "/tasks/999999999", nil, false); resp.StatusCode != http.StatusNotFound {
		t.Errorf("get: status %d, want 404", resp.StatusCode)
	}
	if resp := e.do(http.MethodPut, "/tasks/999999999/attachment", []byte("x"), true); resp.StatusCode != http.StatusNotFound {
		t.Errorf("upload to a missing task: status %d, want 404", resp.StatusCode)
	}
}
