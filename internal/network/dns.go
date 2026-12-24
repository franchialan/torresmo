package network

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/torresmo-dev/torresmo/internal/runtime"
)

// DNSEntry holds DNS configuration for a service entry.
type DNSEntry struct {
	ServiceName string
	Namespace   string
	ClusterIP   string
}

// DNSManager manages DNS resolution within the cluster.
// It uses /etc/hosts injection into each container for service discovery.
type DNSManager struct {
	runtime runtime.ContainerRuntime
}

func NewDNSManager(rt runtime.ContainerRuntime) *DNSManager {
	return &DNSManager{runtime: rt}
}

// BuildHostsEntries generates /etc/hosts style entries for all services.
// Format:
//
//	<clusterIP>  <serviceName>.<namespace>.svc.torresmo.local <serviceName>.<namespace>.svc <serviceName>.<namespace>
func BuildHostsEntries(entries []DNSEntry) string {
	var sb strings.Builder
	for _, e := range entries {
		fqdn := fmt.Sprintf("%s.%s.svc.torresmo.local", e.ServiceName, e.Namespace)
		short := fmt.Sprintf("%s.%s", e.ServiceName, e.Namespace)
		svc := fmt.Sprintf("%s.%s.svc", e.ServiceName, e.Namespace)
		sb.WriteString(fmt.Sprintf("%s\t%s %s %s\n", e.ClusterIP, fqdn, svc, short))
	}
	return sb.String()
}

const (
	hostsBlockBegin = "# BEGIN torresmo services"
	hostsBlockEnd   = "# END torresmo services"
)

// BuildHostsBlock renders the managed /etc/hosts section for a pod in podNamespace.
// Every service resolves as <svc>.<ns>, <svc>.<ns>.svc and <svc>.<ns>.svc.torresmo.local;
// services in the pod's own namespace also resolve by their short name.
// It returns "" when there are no entries, which removes the section.
func BuildHostsBlock(entries []DNSEntry, podNamespace string) string {
	if len(entries) == 0 {
		return ""
	}
	sorted := append([]DNSEntry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Namespace != sorted[j].Namespace {
			return sorted[i].Namespace < sorted[j].Namespace
		}
		return sorted[i].ServiceName < sorted[j].ServiceName
	})

	var sb strings.Builder
	sb.WriteString(hostsBlockBegin + "\n")
	for _, e := range sorted {
		names := []string{
			fmt.Sprintf("%s.%s.svc.torresmo.local", e.ServiceName, e.Namespace),
			fmt.Sprintf("%s.%s.svc", e.ServiceName, e.Namespace),
			fmt.Sprintf("%s.%s", e.ServiceName, e.Namespace),
		}
		if e.Namespace == podNamespace {
			names = append(names, e.ServiceName)
		}
		sb.WriteString(e.ClusterIP + "\t" + strings.Join(names, " ") + "\n")
	}
	sb.WriteString(hostsBlockEnd + "\n")
	return sb.String()
}

// hostsUpdateScript replaces the managed section of a hosts file in place.
// The file is rewritten rather than replaced because container runtimes
// bind-mount /etc/hosts. The block is passed as $1 so it is never parsed by the shell.
const hostsUpdateScript = `f="$2"; t=/tmp/.torresmo-hosts.$$
sed '/^` + hostsBlockBegin + `$/,/^` + hostsBlockEnd + `$/d' "$f" > "$t" || exit 1
{ cat "$t"; [ -n "$(tail -c 1 "$t")" ] && echo; printf '%s' "$1"; } > "$f"
rc=$?; rm -f "$t"; exit $rc`

// HostsUpdateCommand returns the command that installs block into /etc/hosts.
func HostsUpdateCommand(block string) []string {
	return hostsUpdateCommand(block, "/etc/hosts")
}

func hostsUpdateCommand(block, path string) []string {
	return []string{"sh", "-c", hostsUpdateScript, "sh", block, path}
}

// UpdateContainerHosts injects hosts entries into a running container's /etc/hosts
// by exec'ing a shell command.
func (d *DNSManager) UpdateContainerHosts(ctx context.Context, containerID string, entries []DNSEntry) error {
	if len(entries) == 0 {
		return nil
	}

	hostsContent := BuildHostsEntries(entries)

	// Append to /etc/hosts inside the container
	cmd := []string{"sh", "-c", fmt.Sprintf(
		`printf '\n# Torresmo service discovery\n%s' >> /etc/hosts`,
		hostsContent,
	)}

	result, err := d.runtime.ExecInContainer(ctx, containerID, cmd, runtime.ExecOptions{})
	if err != nil {
		return fmt.Errorf("failed to update /etc/hosts in container %s: %w", containerID, err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("failed to update /etc/hosts (exit code %d): %s", result.ExitCode, result.Output)
	}

	return nil
}

// UpdateAllContainersHosts updates /etc/hosts in all containers of a cluster.
func (d *DNSManager) UpdateAllContainersHosts(ctx context.Context, clusterName string, entries []DNSEntry) error {
	containers, err := d.runtime.ListContainers(ctx, map[string]string{
		"torresmo.dev/managed": "true",
		"torresmo.dev/cluster": clusterName,
	})
	if err != nil {
		return fmt.Errorf("failed to list cluster containers: %w", err)
	}

	for _, c := range containers {
		if c.State != "running" {
			continue
		}
		if err := d.UpdateContainerHosts(ctx, c.ID, entries); err != nil {
			// Log but don't fail — some containers might not have sh
			continue
		}
	}

	return nil
}
