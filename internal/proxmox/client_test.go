package proxmox

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestClusterTasks_RequestsPathWithoutTypefilter guards against the
// regression where a `typefilter=vzdump` query parameter was sent: the
// /cluster/tasks schema rejects unknown params with HTTP 400. vzdump
// filtering happens client-side in the eventdetect.TasksWatcher.
func TestClusterTasks_RequestsPathWithoutTypefilter(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()

	c := New(Config{APIURL: srv.URL, APITokenID: "root@pam!claude", APITokenSecret: "secret"})
	if _, err := c.ClusterTasks(context.Background()); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if gotPath != "/api2/json/cluster/tasks" {
		t.Errorf("path = %q, want /api2/json/cluster/tasks", gotPath)
	}
	if gotQuery != "" {
		t.Errorf("query = %q, want empty — the /cluster/tasks schema rejects a typefilter param", gotQuery)
	}
}
