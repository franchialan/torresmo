package runtime

import (
	"context"
	"slices"
	"testing"
)

// The orchestrator tests rely on the mock following Docker's networking rules;
// these pin the rules down (TestNetworkEndpoints checks the real daemon).
func TestMockNetworkingFollowsDocker(t *testing.T) {
	ctx := context.Background()
	m := NewMockRuntime()
	if _, err := m.CreateNetwork(ctx, "env", NetworkOptions{Subnet: "10.250.0.0/24", Labels: map[string]string{"torresmo.dev/cluster": "dev"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateNetwork(ctx, "env--cache", NetworkOptions{Subnet: "10.250.1.0/24"}); err != nil {
		t.Fatal(err)
	}

	server, err := m.CreateContainer(ctx, &ContainerConfig{
		Name: "redis-0", Networks: []string{"env", "env--cache"},
		Endpoints: map[string]EndpointOptions{
			"env":        {Aliases: []string{"redis.cache"}, IP: "10.250.0.10"},
			"env--cache": {Aliases: []string{"redis"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sameNS, _ := m.CreateContainer(ctx, &ContainerConfig{Name: "a", Networks: []string{"env", "env--cache"}})
	otherNS, _ := m.CreateContainer(ctx, &ContainerConfig{Name: "b", Networks: []string{"env"}})

	info, _ := m.InspectContainer(ctx, server)
	if ep := info.NetworkSettings.Networks["env"]; ep.IPAddress != "10.250.0.10" || !slices.Equal(ep.Aliases, []string{"redis.cache"}) {
		t.Errorf("env endpoint = %+v", ep)
	}
	nsIP := info.NetworkSettings.Networks["env--cache"].IPAddress
	if nsIP != "10.250.1.2" {
		t.Errorf("namespace IP = %q, want the first free address 10.250.1.2", nsIP)
	}

	cases := []struct {
		from, name string
		want       []string
	}{
		{sameNS, "redis", []string{nsIP}},
		{sameNS, "redis.cache", []string{"10.250.0.10"}},
		{otherNS, "redis", nil},
		{otherNS, "redis.cache", []string{"10.250.0.10"}},
		{otherNS, "redis-0", []string{"10.250.0.10"}},
		{otherNS, "nope", nil},
	}
	for _, c := range cases {
		if got := m.Resolve(c.from, c.name); !slices.Equal(got, c.want) {
			t.Errorf("Resolve(%s, %q) = %v, want %v", c.from, c.name, got, c.want)
		}
	}

	errs := map[string]error{
		"connect twice":         m.ConnectNetwork(ctx, "env", server, EndpointOptions{}),
		"connect unknown net":   m.ConnectNetwork(ctx, "missing", server, EndpointOptions{}),
		"IP outside subnet":     m.ConnectNetwork(ctx, "env--cache", otherNS, EndpointOptions{IP: "10.250.0.99"}),
		"disconnect not joined": m.DisconnectNetwork(ctx, "env--cache", otherNS),
		"remove busy network":   m.RemoveNetwork(ctx, "env"),
	}
	for what, err := range errs {
		if err == nil {
			t.Errorf("%s: want an error, like Docker", what)
		}
	}
	if err := m.ConnectNetwork(ctx, "env--cache", otherNS, EndpointOptions{IP: "10.250.1.2"}); err == nil {
		t.Error("duplicate IP on a network: want an error")
	}

	// Re-attach with new aliases, keeping the IP.
	if err := m.DisconnectNetwork(ctx, "env", server); err != nil {
		t.Fatal(err)
	}
	if got := m.Resolve(otherNS, "redis.cache"); got != nil {
		t.Errorf("after disconnect, redis.cache = %v", got)
	}
	if err := m.ConnectNetwork(ctx, "env", server, EndpointOptions{Aliases: []string{"redis.cache", "api.cache"}, IP: "10.250.0.10"}); err != nil {
		t.Fatal(err)
	}
	if got := m.Resolve(otherNS, "api.cache"); !slices.Equal(got, []string{"10.250.0.10"}) {
		t.Errorf("api.cache = %v", got)
	}

	if nets, _ := m.ListNetworks(ctx, map[string]string{"torresmo.dev/cluster": "dev"}); len(nets) != 1 || nets[0].Name != "env" || nets[0].Subnet != "10.250.0.0/24" {
		t.Errorf("ListNetworks by label = %+v", nets)
	}
	for _, id := range []string{server, sameNS, otherNS} {
		_ = m.RemoveContainer(ctx, id, true)
	}
	if err := m.RemoveNetwork(ctx, "env"); err != nil {
		t.Errorf("remove network with no containers: %v", err)
	}
}

func TestMockReplicasShareAnAlias(t *testing.T) {
	ctx := context.Background()
	m := NewMockRuntime()
	_, _ = m.CreateNetwork(ctx, "env", NetworkOptions{Subnet: "10.250.0.0/24"})
	ep := map[string]EndpointOptions{"env": {Aliases: []string{"web.default"}}}
	a, _ := m.CreateContainer(ctx, &ContainerConfig{Name: "web-1", Networks: []string{"env"}, Endpoints: ep})
	b, _ := m.CreateContainer(ctx, &ContainerConfig{Name: "web-2", Networks: []string{"env"}, Endpoints: ep})
	if got := m.Resolve(a, "web.default"); len(got) != 2 {
		t.Errorf("web.default = %v, want both replicas (round-robin)", got)
	}
	_ = m.RemoveContainer(ctx, b, true)
	if got := m.Resolve(a, "web.default"); len(got) != 1 {
		t.Errorf("after removing a replica, web.default = %v", got)
	}
}

func TestMockVolumes(t *testing.T) {
	ctx := context.Background()
	m := NewMockRuntime()
	labels := map[string]string{"torresmo.dev/cluster": "dev"}
	if _, err := m.CreateVolume(ctx, "data", labels); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateVolume(ctx, "data", nil); err != nil {
		t.Errorf("CreateVolume is idempotent in Docker: %v", err)
	}
	id, _ := m.CreateContainer(ctx, &ContainerConfig{Name: "pg", Volumes: []VolumeMount{{Source: "data", Target: "/var/lib/postgresql/data"}}})
	if err := m.RemoveVolume(ctx, "data"); err == nil {
		t.Error("removing a mounted volume: want an error")
	}
	if vols, _ := m.ListVolumes(ctx, labels); len(vols) != 1 || vols[0].Name != "data" {
		t.Errorf("ListVolumes by label = %+v (labels must survive a second create)", vols)
	}
	_ = m.RemoveContainer(ctx, id, true)
	if err := m.RemoveVolume(ctx, "data"); err != nil || m.VolumeExists("data") {
		t.Errorf("RemoveVolume = %v, exists=%v", err, m.VolumeExists("data"))
	}
}
