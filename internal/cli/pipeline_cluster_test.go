package cli

import (
	"sort"
	"strings"
	"testing"

	"github.com/torresmo-dev/torresmo/internal/storage"
)

func TestServiceHosts(t *testing.T) {
	got := serviceHosts([]storage.ServiceRecord{
		{Name: "redis", Namespace: "default", ClusterIP: "10.244.0.3"},
		{Name: "db", Namespace: "data", ClusterIP: "10.244.0.4"},
		{Name: "pending", Namespace: "default", ClusterIP: ""},
	})
	want := []string{
		"db.data.svc.torresmo.local:10.244.0.4", "db.data.svc:10.244.0.4", "db.data:10.244.0.4",
		"redis.default.svc.torresmo.local:10.244.0.3", "redis.default.svc:10.244.0.3", "redis.default:10.244.0.3", "redis:10.244.0.3",
	}
	if strings.Join(got, " ") != strings.Join(sortedCopy(want), " ") {
		t.Errorf("hosts =\n%v\nwant\n%v", got, sortedCopy(want))
	}
	for _, h := range got {
		if strings.HasPrefix(h, "pending") || strings.HasPrefix(h, "db:") {
			t.Errorf("unexpected entry %q (no endpoint / short name outside default)", h)
		}
	}
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}
