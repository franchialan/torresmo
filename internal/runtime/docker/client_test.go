package docker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"

	"github.com/torresmo-dev/torresmo/internal/runtime"
)

// TestRemoveContainerRemovesAnonymousVolumes runs against a real Docker
// daemon: the leak only shows up there. It is skipped when none is reachable.
func TestRemoveContainerRemovesAnonymousVolumes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c, err := New(ctx)
	if err != nil {
		t.Skipf("no Docker daemon: %v", err)
	}

	const img = "alpine:3.19"
	if ok, _ := c.ImageExists(ctx, img); !ok {
		if err := c.PullImage(ctx, img); err != nil {
			t.Skipf("cannot pull %s: %v", img, err)
		}
	}

	// Like the node image, which declares VOLUME /var/lib/docker.
	resp, err := c.cli.ContainerCreate(ctx, &container.Config{
		Image:   img,
		Cmd:     []string{"true"},
		Volumes: map[string]struct{}{"/data": {}},
		Labels:  map[string]string{"torresmo.dev/test": "remove-volumes"},
	}, nil, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	info, err := c.cli.ContainerInspect(ctx, resp.ID)
	if err != nil {
		t.Fatal(err)
	}
	var vol string
	for _, m := range info.Mounts {
		if m.Destination == "/data" {
			vol = m.Name
		}
	}
	if vol == "" {
		t.Fatal("container has no anonymous volume")
	}
	t.Cleanup(func() { _ = c.cli.VolumeRemove(context.Background(), vol, true) })

	if err := c.RemoveContainer(ctx, resp.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.cli.VolumeInspect(ctx, vol); err == nil {
		t.Errorf("anonymous volume %s survived its container (it leaked on every cluster delete)", vol[:12])
	}
}

// TestNetworkEndpoints checks, against a real daemon, what pods rely on for
// service discovery: aliases and fixed IPs per network, names resolvable only
// from containers on the same network, and re-attaching a running container
// with new aliases without restarting it.
func TestNetworkEndpoints(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	c, err := New(ctx)
	if err != nil {
		t.Skipf("no Docker daemon: %v", err)
	}
	const img = "alpine:3.19"
	if ok, _ := c.ImageExists(ctx, img); !ok {
		if err := c.PullImage(ctx, img); err != nil {
			t.Skipf("cannot pull %s: %v", img, err)
		}
	}

	id := fmt.Sprintf("endpoints-%d", time.Now().UnixNano())
	labels := map[string]string{"torresmo.dev/test": id}
	envNet, nsNet := "torresmo-test-"+id, "torresmo-test-"+id+"--cache"

	// A /24 outside Torresmo's cluster ranges; retried if the host uses it.
	var subnet, prefix string
	for i := 0; i < 20 && subnet == ""; i++ {
		prefix = fmt.Sprintf("10.255.%d", (time.Now().Nanosecond()/1000+i)%250+1)
		if _, err := c.CreateNetwork(ctx, envNet, runtime.NetworkOptions{Subnet: prefix + ".0/24", Labels: labels}); err == nil {
			subnet = prefix + ".0/24"
		}
	}
	if subnet == "" {
		t.Skip("no free test subnet")
	}
	t.Cleanup(func() { _ = c.RemoveNetwork(context.Background(), envNet) })
	if _, err := c.CreateNetwork(ctx, nsNet, runtime.NetworkOptions{Labels: labels}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.RemoveNetwork(context.Background(), nsNet) })

	run := func(name string, networks []string, endpoints map[string]runtime.EndpointOptions) string {
		t.Helper()
		cid, err := c.CreateContainer(ctx, &runtime.ContainerConfig{
			Name: name + "-" + id, Image: img, Command: []string{"sleep", "300"},
			Labels: labels, Networks: networks, Endpoints: endpoints,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.RemoveContainer(context.Background(), cid, true) })
		if err := c.StartContainer(ctx, cid); err != nil {
			t.Fatal(err)
		}
		return cid
	}
	resolve := func(cid, name string) string {
		t.Helper()
		res, err := c.ExecInContainer(ctx, cid, []string{"sh", "-c", "getent hosts " + name + " | cut -d' ' -f1"}, runtime.ExecOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(res.Output)
	}

	serverIP := prefix + ".10"
	server := run("server", []string{envNet, nsNet}, map[string]runtime.EndpointOptions{
		envNet: {Aliases: []string{"svc.cache"}, IP: serverIP},
		nsNet:  {Aliases: []string{"svc"}},
	})
	client := run("client", []string{envNet}, nil)

	info, err := c.InspectContainer(ctx, server)
	if err != nil {
		t.Fatal(err)
	}
	if ep := info.NetworkSettings.Networks[envNet]; ep.IPAddress != serverIP || !slices.Contains(ep.Aliases, "svc.cache") {
		t.Errorf("env endpoint = %+v, want IP %s with alias svc.cache", ep, serverIP)
	}
	if ep, ok := info.NetworkSettings.Networks[nsNet]; !ok || !slices.Contains(ep.Aliases, "svc") {
		t.Errorf("namespace endpoint = %+v (attached %v), want alias svc", ep, ok)
	}

	if got := resolve(client, "svc.cache"); got != serverIP {
		t.Errorf("svc.cache from the env network = %q, want %s", got, serverIP)
	}
	if got := resolve(client, "svc"); got != "" {
		t.Errorf("svc resolved to %q from a container outside the namespace network", got)
	}

	// New aliases on a running container: reconnect, keeping the IP.
	if err := c.DisconnectNetwork(ctx, envNet, server); err != nil {
		t.Fatal(err)
	}
	if err := c.ConnectNetwork(ctx, envNet, server, runtime.EndpointOptions{Aliases: []string{"svc.cache", "api.cache"}, IP: serverIP}); err != nil {
		t.Fatal(err)
	}
	if info, _ := c.InspectContainer(ctx, server); info == nil || info.State != "running" {
		t.Error("server stopped while its aliases changed")
	}
	if got := resolve(client, "api.cache"); got != serverIP {
		t.Errorf("api.cache after reconnect = %q, want %s", got, serverIP)
	}

	if nets, err := c.ListNetworks(ctx, labels); err != nil || len(nets) != 2 {
		t.Errorf("ListNetworks by label = %v, %v; want the 2 test networks", nets, err)
	} else {
		for _, n := range nets {
			if n.Name == envNet && n.Subnet != subnet {
				t.Errorf("subnet of %s = %q, want %s", envNet, n.Subnet, subnet)
			}
		}
	}

	vol := "torresmo-test-" + id
	if _, err := c.CreateVolume(ctx, vol, labels); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.RemoveVolume(context.Background(), vol) })
	if vols, err := c.ListVolumes(ctx, labels); err != nil || len(vols) != 1 || vols[0].Name != vol {
		t.Errorf("ListVolumes by label = %v, %v; want [%s]", vols, err, vol)
	}
}

// TestEntrypointOverride runs the relay's pattern: an image whose entrypoint
// is a binary, started with a shell instead.
func TestEntrypointOverride(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c, err := New(ctx)
	if err != nil {
		t.Skipf("no Docker daemon: %v", err)
	}
	const img = "alpine:3.19"
	if ok, _ := c.ImageExists(ctx, img); !ok {
		if err := c.PullImage(ctx, img); err != nil {
			t.Skipf("cannot pull %s: %v", img, err)
		}
	}
	id, err := c.CreateContainer(ctx, &runtime.ContainerConfig{
		Name: fmt.Sprintf("torresmo-test-entrypoint-%d", time.Now().UnixNano()), Image: img,
		Entrypoint: []string{"sh", "-c"}, Command: []string{"exit 7"},
		Labels: map[string]string{"torresmo.dev/test": "entrypoint"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.RemoveContainer(context.Background(), id, true) })
	if err := c.StartContainer(ctx, id); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		info, err := c.InspectContainer(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if info.State == "exited" {
			if info.ExitCode != 7 {
				t.Errorf("exit code = %d, want 7 from the overridden entrypoint", info.ExitCode)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("container did not exit")
}
