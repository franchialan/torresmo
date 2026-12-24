package network

import (
	"encoding/binary"
	"fmt"
	"net"
	"strings"
)

// Network roles, stored in the LabelNetworkRole label.
const (
	LabelNetworkRole = "torresmo.dev/network"
	RoleEnvironment  = "environment"
	RoleNamespace    = "namespace"
)

// ClusterDomain is the DNS suffix of fully qualified service names.
const ClusterDomain = "svc.torresmo.local"

// NetworkName is the environment network of a cluster: every pod joins it,
// and it carries the namespace-qualified names (<svc>.<ns>, <pod>.<ns>).
func NetworkName(clusterName string) string {
	return "torresmo-" + clusterName
}

// NamespaceNetworkName is the network shared by the pods of one namespace.
// It carries the short names (<svc>, <pod>), so they only resolve from
// inside that namespace.
func NamespaceNetworkName(clusterName, namespace string) string {
	return "torresmo-" + clusterName + "--" + namespace
}

// PodContainerName is the runtime container name of a pod. "_" cannot appear
// in cluster, namespace or pod names, which keeps it unambiguous.
func PodContainerName(clusterName, namespace, pod string) string {
	return "torresmo-" + clusterName + "_" + namespace + "_" + pod
}

// ServiceNames returns the names a service is reachable at from any namespace.
func ServiceNames(service, namespace string) []string {
	return []string{
		service + "." + namespace,
		service + "." + namespace + ".svc",
		service + "." + namespace + "." + ClusterDomain,
	}
}

// SplitPodCIDR divides a cluster's address block between its networks: the
// environment network gets the lower half, and namespace networks get /24s
// from the upper half (128 of them for the default /16). Blocks smaller than
// a /23 are used whole by the environment network, and namespace networks
// then get their subnet from the runtime.
func SplitPodCIDR(podCIDR string) (env string, namespaces []string, err error) {
	_, block, err := net.ParseCIDR(podCIDR)
	if err != nil || block.IP.To4() == nil {
		return "", nil, fmt.Errorf("invalid pod CIDR %q: must be an IPv4 CIDR", podCIDR)
	}
	ones, _ := block.Mask.Size()
	if ones > 23 {
		return block.String(), nil, nil
	}
	base := binary.BigEndian.Uint32(block.IP.To4())
	half := uint32(1) << (32 - ones - 1)
	env = fmt.Sprintf("%s/%d", ipv4(base), ones+1)
	for addr := base + half; addr < base+2*half; addr += 256 {
		namespaces = append(namespaces, ipv4(addr).String()+"/24")
	}
	return env, namespaces, nil
}

func ipv4(v uint32) net.IP {
	ip := make(net.IP, 4)
	binary.BigEndian.PutUint32(ip, v)
	return ip
}

// IsSubnetOverlap reports whether a network creation failed because the
// subnet is already used by another network.
func IsSubnetOverlap(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "overlaps") || strings.Contains(msg, "subnet is already used")
}

// IsAlreadyExists reports whether a network creation failed because a network
// with that name exists (e.g. created concurrently by another command).
func IsAlreadyExists(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "already exists")
}
