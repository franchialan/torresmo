package cli

import (
	"testing"

	"github.com/spf13/cobra"
)

func TestAddonInstallArgs(t *testing.T) {
	newCmd := func(manifest string) *cobra.Command {
		c := &cobra.Command{}
		c.Flags().String("from-manifest", "", "")
		if manifest != "" {
			_ = c.Flags().Set("from-manifest", manifest)
		}
		return c
	}
	cases := []struct {
		manifest string
		args     []string
		ok       bool
	}{
		{"", []string{"redis"}, true},
		{"", nil, false},
		{"", []string{"a", "b"}, false},
		{"addon.yaml", nil, true},              // documented form: name comes from the manifest
		{"addon.yaml", []string{"nats"}, true}, // name allowed, checked against the manifest
		{"addon.yaml", []string{"a", "b"}, false},
	}
	for _, c := range cases {
		err := addonInstallArgs(newCmd(c.manifest), c.args)
		if (err == nil) != c.ok {
			t.Errorf("manifest=%q args=%v: err=%v, want ok=%v", c.manifest, c.args, err, c.ok)
		}
	}
}
