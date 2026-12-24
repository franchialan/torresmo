package docker

import (
	"context"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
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
