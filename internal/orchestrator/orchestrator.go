package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	v1 "github.com/torresmo-dev/torresmo/api/v1"
	"github.com/torresmo-dev/torresmo/internal/network"
	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"

	"gopkg.in/yaml.v3"
)

var nameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Orchestrator manages pods, deployments, services and namespaces within a cluster.
type Orchestrator struct {
	runtime   runtime.ContainerRuntime
	store     storage.Store
	scheduler *Scheduler
}

func New(rt runtime.ContainerRuntime, store storage.Store) *Orchestrator {
	return &Orchestrator{
		runtime:   rt,
		store:     store,
		scheduler: NewScheduler(store),
	}
}

// --- Namespace methods ---

func (o *Orchestrator) CreateNamespace(ctx context.Context, clusterName, name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("invalid namespace name %q: must match [a-z0-9][a-z0-9-]{0,61}[a-z0-9]", name)
	}

	if _, err := o.store.GetNamespace(ctx, clusterName, name); err == nil {
		return fmt.Errorf("namespace %q already exists in cluster %q", name, clusterName)
	}

	now := time.Now().Unix()
	ns := &storage.NamespaceRecord{
		Name:        name,
		ClusterName: clusterName,
		Phase:       "Active",
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := o.store.SaveNamespace(ctx, ns); err != nil {
		return fmt.Errorf("saving namespace: %w", err)
	}

	o.emitEvent(ctx, clusterName, name, "Namespace", name, "Normal", "Created", fmt.Sprintf("Namespace %q created", name))
	return nil
}

func (o *Orchestrator) GetNamespace(ctx context.Context, clusterName, name string) (*storage.NamespaceRecord, error) {
	return o.store.GetNamespace(ctx, clusterName, name)
}

func (o *Orchestrator) ListNamespaces(ctx context.Context, clusterName string) ([]storage.NamespaceRecord, error) {
	return o.store.ListNamespaces(ctx, clusterName)
}

func (o *Orchestrator) DeleteNamespace(ctx context.Context, clusterName, name string) error {
	pods, err := o.store.ListPods(ctx, clusterName, name)
	if err != nil {
		return fmt.Errorf("checking pods in namespace: %w", err)
	}
	if len(pods) > 0 {
		return fmt.Errorf("cannot delete namespace %q: %d pods still exist", name, len(pods))
	}

	if err := o.store.DeleteNamespace(ctx, clusterName, name); err != nil {
		return fmt.Errorf("deleting namespace: %w", err)
	}

	o.emitEvent(ctx, clusterName, name, "Namespace", name, "Normal", "Deleted", fmt.Sprintf("Namespace %q deleted", name))
	return nil
}

// ensureNamespace creates the given namespace if it does not exist.
func (o *Orchestrator) ensureNamespace(ctx context.Context, clusterName, namespace string) error {
	if _, err := o.store.GetNamespace(ctx, clusterName, namespace); err == nil {
		return nil
	}
	return o.CreateNamespace(ctx, clusterName, namespace)
}

// --- Pod methods ---

func (o *Orchestrator) CreatePod(ctx context.Context, clusterName string, pod *v1.Pod) error {
	namespace := pod.Namespace
	if namespace == "" {
		namespace = "default"
	}

	if err := o.ensureNamespace(ctx, clusterName, namespace); err != nil {
		return fmt.Errorf("ensuring namespace: %w", err)
	}

	if len(pod.Spec.Containers) == 0 {
		return fmt.Errorf("pod %q must have at least one container", pod.Name)
	}

	var ports []int
	for _, p := range pod.Spec.Containers[0].Ports {
		ports = append(ports, p.ContainerPort)
	}
	node, err := o.scheduler.PickNode(ctx, clusterName, ports)
	if err != nil {
		return fmt.Errorf("scheduling pod: %w", err)
	}

	if o.isDinDNode(ctx, node.ContainerID) {
		err = o.createPodInNode(ctx, clusterName, pod, node)
	} else {
		// Fallback: create pod as sibling container
		err = o.createPodDirect(ctx, clusterName, pod, node)
	}
	if err != nil {
		return err
	}

	o.syncServiceDNS(ctx, clusterName)
	return nil
}

// isDinDNode checks if a node container has Docker running inside it.
func (o *Orchestrator) isDinDNode(ctx context.Context, containerID string) bool {
	result, err := o.runtime.ExecInContainer(ctx, containerID, []string{"docker", "info"}, runtime.ExecOptions{})
	if err != nil {
		return false
	}
	return result != nil && result.ExitCode == 0
}

// createPodInNode creates a pod container INSIDE a DinD node via docker exec.
func (o *Orchestrator) createPodInNode(ctx context.Context, clusterName string, pod *v1.Pod, node *storage.NodeRecord) error {
	namespace := pod.Namespace
	if namespace == "" {
		namespace = "default"
	}

	container := pod.Spec.Containers[0]

	// Build docker run command to execute inside the node
	innerName := dindContainerName(namespace, pod.Name)
	args := []string{"docker", "run", "-d", "--name", innerName}

	// Add env vars
	for _, e := range container.Env {
		args = append(args, "-e", e.Name+"="+e.Value)
	}

	// Add port mappings
	for _, p := range container.Ports {
		proto := p.Protocol
		if proto == "" {
			proto = "tcp"
		}
		args = append(args, "-p", fmt.Sprintf("%d:%d/%s", p.ContainerPort, p.ContainerPort, proto))
	}

	// Add labels
	args = append(args, "--label", "torresmo.dev/managed=true")
	args = append(args, "--label", "torresmo.dev/cluster="+clusterName)
	args = append(args, "--label", "torresmo.dev/namespace="+namespace)
	args = append(args, "--label", "torresmo.dev/pod="+pod.Name)

	// Image and command
	args = append(args, container.Image)
	args = append(args, containerArgv(container)...)

	// Pull image inside the node first
	pullResult, _ := o.runtime.ExecInContainer(ctx, node.ContainerID,
		[]string{"docker", "pull", container.Image}, runtime.ExecOptions{})
	if pullResult != nil && pullResult.ExitCode != 0 {
		return fmt.Errorf("failed to pull image %q inside node: exit code %d", container.Image, pullResult.ExitCode)
	}

	// Run the container inside the node
	result, err := o.runtime.ExecInContainer(ctx, node.ContainerID, args, runtime.ExecOptions{})
	if err != nil {
		return fmt.Errorf("creating pod %q inside node %q: %w", pod.Name, node.Name, err)
	}
	if result != nil && result.ExitCode != 0 {
		return fmt.Errorf("creating pod %q inside node %q: exit code %d, output: %s", pod.Name, node.Name, result.ExitCode, result.Output)
	}

	// Get the container ID from the output (docker run -d prints the container ID)
	innerContainerID := ""
	if result != nil {
		innerContainerID = strings.TrimSpace(stripDockerHeader(result.Output))
	}

	// Get the pod IP from inside the node
	podIP := ""
	if innerContainerID != "" {
		ipResult, _ := o.runtime.ExecInContainer(ctx, node.ContainerID,
			[]string{"docker", "inspect", "--format", "{{.NetworkSettings.IPAddress}}", innerContainerID},
			runtime.ExecOptions{})
		if ipResult != nil {
			podIP = strings.TrimSpace(stripDockerHeader(ipResult.Output))
		}
	}

	// Store DinD metadata in the labels
	podLabels := make(map[string]string)
	for k, v := range pod.Labels {
		podLabels[k] = v
	}
	podLabels["torresmo.dev/dind"] = "true"
	podLabels[labelInnerName] = innerName
	podLabels["torresmo.dev/dind-node"] = node.ContainerID

	cmdJSON, _ := json.Marshal(container.Command)
	labelsJSON, _ := json.Marshal(podLabels)
	envJSON, _ := json.Marshal(container.Env)
	portsJSON, _ := json.Marshal(container.Ports)

	now := time.Now().Unix()
	podRec := &storage.PodRecord{
		Name:        pod.Name,
		ClusterName: clusterName,
		Namespace:   namespace,
		ContainerID: innerContainerID,
		Image:       container.Image,
		Command:     string(cmdJSON),
		Phase:       "Running",
		Node:        node.Name,
		PodIP:       podIP,
		Restarts:    0,
		Labels:      string(labelsJSON),
		Env:         string(envJSON),
		Ports:       string(portsJSON),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := o.store.SavePod(ctx, podRec); err != nil {
		return fmt.Errorf("saving pod record: %w", err)
	}

	o.emitEvent(ctx, clusterName, namespace, "Pod", pod.Name, "Normal", "Scheduled", fmt.Sprintf("Pod scheduled on node %s (DinD)", node.Name))
	o.emitEvent(ctx, clusterName, namespace, "Pod", pod.Name, "Normal", "Started", "Pod started inside node")
	return nil
}

// createPodDirect creates a pod as a sibling container on the host runtime.
func (o *Orchestrator) createPodDirect(ctx context.Context, clusterName string, pod *v1.Pod, node *storage.NodeRecord) error {
	namespace := pod.Namespace
	if namespace == "" {
		namespace = "default"
	}

	container := pod.Spec.Containers[0]

	containerName := fmt.Sprintf("torresmo-%s-%s-%s", clusterName, namespace, pod.Name)

	var envVars []string
	for _, e := range container.Env {
		envVars = append(envVars, e.Name+"="+e.Value)
	}

	var portMappings []runtime.PortMapping
	for _, p := range container.Ports {
		proto := p.Protocol
		if proto == "" {
			proto = "tcp"
		}
		portMappings = append(portMappings, runtime.PortMapping{
			ContainerPort: p.ContainerPort,
			Protocol:      proto,
		})
	}

	labels := map[string]string{
		"torresmo.dev/managed":   "true",
		"torresmo.dev/cluster":   clusterName,
		"torresmo.dev/namespace": namespace,
		"torresmo.dev/pod":       pod.Name,
	}
	for k, v := range pod.Labels {
		labels[k] = v
	}

	networkName := "torresmo-" + clusterName

	// Ensure the container image is available locally.
	if exists, _ := o.runtime.ImageExists(ctx, container.Image); !exists {
		if err := o.runtime.PullImage(ctx, container.Image); err != nil {
			return fmt.Errorf("pulling image %q for pod %q: %w", container.Image, pod.Name, err)
		}
	}

	cID, err := o.runtime.CreateContainer(ctx, &runtime.ContainerConfig{
		Name:     containerName,
		Image:    container.Image,
		Command:  containerArgv(container),
		Env:      envVars,
		Labels:   labels,
		Ports:    portMappings,
		Networks: []string{networkName},
	})
	if err != nil {
		return fmt.Errorf("creating container for pod %q: %w", pod.Name, err)
	}

	if err := o.runtime.StartContainer(ctx, cID); err != nil {
		return fmt.Errorf("starting container for pod %q: %w", pod.Name, err)
	}

	var podIP string
	detail, err := o.runtime.InspectContainer(ctx, cID)
	if err == nil {
		podIP = detail.NetworkSettings.IPAddress
		if podIP == "" {
			if ep, ok := detail.NetworkSettings.Networks[networkName]; ok {
				podIP = ep.IPAddress
			}
		}
	}

	cmdJSON, _ := json.Marshal(container.Command)
	labelsJSON, _ := json.Marshal(pod.Labels)
	envJSON, _ := json.Marshal(container.Env)
	portsJSON, _ := json.Marshal(container.Ports)

	now := time.Now().Unix()
	podRec := &storage.PodRecord{
		Name:        pod.Name,
		ClusterName: clusterName,
		Namespace:   namespace,
		ContainerID: cID,
		Image:       container.Image,
		Command:     string(cmdJSON),
		Phase:       "Running",
		Node:        node.Name,
		PodIP:       podIP,
		Restarts:    0,
		Labels:      string(labelsJSON),
		Env:         string(envJSON),
		Ports:       string(portsJSON),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := o.store.SavePod(ctx, podRec); err != nil {
		return fmt.Errorf("saving pod record: %w", err)
	}

	o.emitEvent(ctx, clusterName, namespace, "Pod", pod.Name, "Normal", "Scheduled", fmt.Sprintf("Pod scheduled on node %s", node.Name))
	o.emitEvent(ctx, clusterName, namespace, "Pod", pod.Name, "Normal", "Started", "Pod started")
	return nil
}

// GetPod returns a pod with its phase refreshed from the container runtime.
func (o *Orchestrator) GetPod(ctx context.Context, clusterName, namespace, name string) (*storage.PodRecord, error) {
	pod, err := o.store.GetPod(ctx, clusterName, namespace, name)
	if err != nil {
		return nil, err
	}
	pods := []storage.PodRecord{*pod}
	o.refreshPodPhases(ctx, pods)
	return &pods[0], nil
}

// ListPods returns pods with their phase refreshed from the container runtime.
func (o *Orchestrator) ListPods(ctx context.Context, clusterName, namespace string) ([]storage.PodRecord, error) {
	var pods []storage.PodRecord
	var err error
	if namespace == "" {
		pods, err = o.store.ListAllPods(ctx, clusterName)
	} else {
		pods, err = o.store.ListPods(ctx, clusterName, namespace)
	}
	if err != nil {
		return nil, err
	}
	o.refreshPodPhases(ctx, pods)
	return pods, nil
}

// ErrNotFound is returned (wrapped) when the requested resource does not exist.
var ErrNotFound = errors.New("not found")

// DeletePod removes a pod's container and record. If the container cannot be
// removed the record is kept and an error is returned; a container that is
// already gone counts as removed.
func (o *Orchestrator) DeletePod(ctx context.Context, clusterName, namespace, name string) error {
	pod, err := o.store.GetPod(ctx, clusterName, namespace, name)
	if err != nil {
		return fmt.Errorf("pod %q: %w (%v)", name, ErrNotFound, err)
	}

	// Check if this pod lives inside a DinD node
	var podLabels map[string]string
	_ = json.Unmarshal([]byte(pod.Labels), &podLabels)

	if podLabels["torresmo.dev/dind"] == "true" {
		nodeContainerID := podLabels["torresmo.dev/dind-node"]
		if nodeContainerID != "" {
			if err := o.deletePodInNode(ctx, pod, nodeContainerID); err != nil {
				return fmt.Errorf("removing pod %q: %w", name, err)
			}
		}
	} else if pod.ContainerID != "" {
		_ = o.runtime.StopContainer(ctx, pod.ContainerID, 10)
		if err := o.runtime.RemoveContainer(ctx, pod.ContainerID, true); err != nil && !isNoSuchContainer(err.Error()) {
			return fmt.Errorf("removing pod %q: %w", name, err)
		}
	}

	if err := o.store.DeletePod(ctx, clusterName, namespace, name); err != nil {
		return fmt.Errorf("deleting pod record: %w", err)
	}

	o.syncServiceDNS(ctx, clusterName)
	o.emitEvent(ctx, clusterName, namespace, "Pod", name, "Normal", "Deleted", fmt.Sprintf("Pod %q deleted", name))
	return nil
}

// deletePodInNode stops and removes a pod container inside a DinD node.
func (o *Orchestrator) deletePodInNode(ctx context.Context, pod *storage.PodRecord, nodeContainerID string) error {
	name := nodeContainerName(pod)
	_, _ = o.runtime.ExecInContainer(ctx, nodeContainerID, []string{"docker", "stop", name}, runtime.ExecOptions{})
	res, err := o.runtime.ExecInContainer(ctx, nodeContainerID, []string{"docker", "rm", "-f", "-v", name}, runtime.ExecOptions{})
	switch {
	case err != nil:
		if isNoSuchContainer(err.Error()) {
			return nil // the node itself is gone, and the pod with it
		}
		return err
	case res != nil && res.ExitCode != 0 && !isNoSuchContainer(res.Output):
		return fmt.Errorf("docker rm %s exited with code %d: %s", name, res.ExitCode, strings.TrimSpace(res.Output))
	}
	return nil
}

func isNoSuchContainer(msg string) bool {
	msg = strings.ToLower(msg)
	return strings.Contains(msg, "no such container") || strings.Contains(msg, "not found")
}

// IsDinDPod returns true if the pod runs inside a DinD node, along with the node's container ID.
func (o *Orchestrator) IsDinDPod(pod *storage.PodRecord) (bool, string) {
	var podLabels map[string]string
	_ = json.Unmarshal([]byte(pod.Labels), &podLabels)
	if podLabels["torresmo.dev/dind"] == "true" {
		return true, podLabels["torresmo.dev/dind-node"]
	}
	return false, ""
}

// ExecInPod executes a command in a pod, routing through the DinD node if needed.
func (o *Orchestrator) ExecInPod(ctx context.Context, pod *storage.PodRecord, cmd []string, opts runtime.ExecOptions) (*runtime.ExecResult, error) {
	isDinD, nodeContainerID := o.IsDinDPod(pod)
	if isDinD && nodeContainerID != "" {
		// Route through the node: docker exec [-i] [-t] <podName> <cmd...>.
		// The inner exec needs -i/-t too, or stdin and the TTY stop at the node.
		dockerCmd := []string{"docker", "exec"}
		if opts.Interactive || opts.Stdin != nil {
			dockerCmd = append(dockerCmd, "-i")
		}
		if opts.TTY {
			dockerCmd = append(dockerCmd, "-t")
		}
		dockerCmd = append(dockerCmd, nodeContainerName(pod))
		dockerCmd = append(dockerCmd, cmd...)
		return o.runtime.ExecInContainer(ctx, nodeContainerID, dockerCmd, opts)
	}
	return o.runtime.ExecInContainer(ctx, pod.ContainerID, cmd, opts)
}

// LogsFromPod retrieves logs from a pod, routing through the DinD node if needed.
func (o *Orchestrator) LogsFromPod(ctx context.Context, pod *storage.PodRecord, logOpts runtime.LogOptions) (io.ReadCloser, error) {
	isDinD, nodeContainerID := o.IsDinDPod(pod)
	if isDinD && nodeContainerID != "" {
		// Route through the node: docker logs <podName>
		dockerCmd := []string{"docker", "logs"}
		if logOpts.Follow {
			dockerCmd = append(dockerCmd, "-f")
		}
		if logOpts.Tail != "" {
			dockerCmd = append(dockerCmd, "--tail", logOpts.Tail)
		}
		if logOpts.Timestamps {
			dockerCmd = append(dockerCmd, "--timestamps")
		}
		dockerCmd = append(dockerCmd, nodeContainerName(pod))

		if logOpts.Follow {
			// For follow mode, stream via pipe
			pr, pw := io.Pipe()
			go func() {
				_, err := o.runtime.ExecInContainer(ctx, nodeContainerID, dockerCmd, runtime.ExecOptions{
					Stdout: pw,
					Stderr: pw,
				})
				if err != nil {
					_ = pw.CloseWithError(err)
				} else {
					_ = pw.Close()
				}
			}()
			return pr, nil
		}

		// For non-follow, capture output and return as reader
		result, err := o.runtime.ExecInContainer(ctx, nodeContainerID, dockerCmd, runtime.ExecOptions{})
		if err != nil {
			return nil, fmt.Errorf("failed to get logs from DinD node: %w", err)
		}
		output := ""
		if result != nil {
			output = stripDockerHeader(result.Output)
		}
		return io.NopCloser(strings.NewReader(output)), nil
	}
	return o.runtime.ContainerLogs(ctx, pod.ContainerID, logOpts)
}

// --- Deployment methods ---

func (o *Orchestrator) ApplyDeployment(ctx context.Context, clusterName string, dep *v1.Deployment) error {
	namespace := dep.Namespace
	if namespace == "" {
		namespace = "default"
	}

	if err := o.ensureNamespace(ctx, clusterName, namespace); err != nil {
		return fmt.Errorf("ensuring namespace: %w", err)
	}

	templateJSON, _ := json.Marshal(dep.Spec.Template.Spec)
	labelsJSON, _ := json.Marshal(dep.Labels)

	selector := dep.Spec.Template.Labels
	if selector == nil {
		selector = map[string]string{}
	}
	selectorJSON, _ := json.Marshal(selector)

	replicas := dep.Spec.Replicas
	if replicas <= 0 {
		replicas = 1
	}

	now := time.Now().Unix()
	existing, err := o.store.GetDeployment(ctx, clusterName, namespace, dep.Name)
	if err == nil {
		existing.Replicas = replicas
		existing.Template = string(templateJSON)
		existing.Labels = string(labelsJSON)
		existing.Selector = string(selectorJSON)
		existing.UpdatedAt = now

		if err := o.store.SaveDeployment(ctx, existing); err != nil {
			return fmt.Errorf("updating deployment: %w", err)
		}

		if err := o.reconcileDeploymentPods(ctx, clusterName, namespace, dep.Name, replicas, dep.Spec.Template.Spec, selector); err != nil {
			return fmt.Errorf("reconciling pods: %w", err)
		}

		o.emitEvent(ctx, clusterName, namespace, "Deployment", dep.Name, "Normal", "Updated", fmt.Sprintf("Deployment %q updated to %d replicas", dep.Name, replicas))
		return nil
	}

	depRec := &storage.DeploymentRecord{
		Name:          dep.Name,
		ClusterName:   clusterName,
		Namespace:     namespace,
		Replicas:      replicas,
		ReadyReplicas: 0,
		Template:      string(templateJSON),
		Labels:        string(labelsJSON),
		Selector:      string(selectorJSON),
		Phase:         "Progressing",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := o.store.SaveDeployment(ctx, depRec); err != nil {
		return fmt.Errorf("saving deployment: %w", err)
	}

	readyCount := 0
	var firstErr error
	for i := 0; i < replicas; i++ {
		podName := dep.Name + "-" + randomSuffix()
		pod := &v1.Pod{
			TypeMeta: v1.TypeMeta{APIVersion: "torresmo.io/v1", Kind: "Pod"},
			ObjectMeta: v1.ObjectMeta{
				Name:      podName,
				Namespace: namespace,
				Labels:    mergeLabels(selector, map[string]string{"torresmo.dev/deployment": dep.Name}),
			},
			Spec: dep.Spec.Template.Spec,
		}
		if err := o.CreatePod(ctx, clusterName, pod); err != nil {
			o.emitEvent(ctx, clusterName, namespace, "Deployment", dep.Name, "Warning", "PodCreateFailed", fmt.Sprintf("Failed to create pod %q: %v", podName, err))
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		readyCount++
	}

	depRec.ReadyReplicas = readyCount
	if readyCount == replicas {
		depRec.Phase = "Available"
	}
	depRec.UpdatedAt = time.Now().Unix()
	if err := o.store.SaveDeployment(ctx, depRec); err != nil {
		return fmt.Errorf("updating deployment status: %w", err)
	}

	o.emitEvent(ctx, clusterName, namespace, "Deployment", dep.Name, "Normal", "Created", fmt.Sprintf("Deployment %q created with %d/%d replicas ready", dep.Name, readyCount, replicas))
	if firstErr != nil {
		return fmt.Errorf("deployment %q: %d/%d replicas created: %w", dep.Name, readyCount, replicas, firstErr)
	}
	return nil
}

func (o *Orchestrator) reconcileDeploymentPods(ctx context.Context, clusterName, namespace, depName string, desiredReplicas int, spec v1.PodSpec, selector map[string]string) error {
	allPods, err := o.store.ListPods(ctx, clusterName, namespace)
	if err != nil {
		return err
	}

	var depPods []storage.PodRecord
	for _, p := range allPods {
		var podLabels map[string]string
		_ = json.Unmarshal([]byte(p.Labels), &podLabels)
		if podLabels["torresmo.dev/deployment"] == depName {
			depPods = append(depPods, p)
		}
	}

	current := len(depPods)
	var errs []error

	if current < desiredReplicas {
		for i := 0; i < desiredReplicas-current; i++ {
			podName := depName + "-" + randomSuffix()
			pod := &v1.Pod{
				TypeMeta: v1.TypeMeta{APIVersion: "torresmo.io/v1", Kind: "Pod"},
				ObjectMeta: v1.ObjectMeta{
					Name:      podName,
					Namespace: namespace,
					Labels:    mergeLabels(selector, map[string]string{"torresmo.dev/deployment": depName}),
				},
				Spec: spec,
			}
			if err := o.CreatePod(ctx, clusterName, pod); err != nil {
				o.emitEvent(ctx, clusterName, namespace, "Deployment", depName, "Warning", "PodCreateFailed", fmt.Sprintf("Failed to create pod %q: %v", podName, err))
				errs = append(errs, err)
			}
		}
	} else if current > desiredReplicas {
		toRemove := current - desiredReplicas
		for i := 0; i < toRemove && i < len(depPods); i++ {
			if err := o.DeletePod(ctx, clusterName, namespace, depPods[i].Name); err != nil {
				errs = append(errs, err)
			}
		}
	}

	// Update ready count.
	updatedPods, _ := o.store.ListPods(ctx, clusterName, namespace)
	readyCount := 0
	for _, p := range updatedPods {
		var podLabels map[string]string
		_ = json.Unmarshal([]byte(p.Labels), &podLabels)
		if podLabels["torresmo.dev/deployment"] == depName && p.Phase == "Running" {
			readyCount++
		}
	}

	dep, err := o.store.GetDeployment(ctx, clusterName, namespace, depName)
	if err == nil {
		dep.ReadyReplicas = readyCount
		if readyCount >= desiredReplicas {
			dep.Phase = "Available"
		} else {
			dep.Phase = "Progressing"
		}
		dep.UpdatedAt = time.Now().Unix()
		_ = o.store.SaveDeployment(ctx, dep)
	}

	return errors.Join(errs...)
}

func (o *Orchestrator) ListDeployments(ctx context.Context, clusterName, namespace string) ([]storage.DeploymentRecord, error) {
	return o.store.ListDeployments(ctx, clusterName, namespace)
}

func (o *Orchestrator) DeleteDeployment(ctx context.Context, clusterName, namespace, name string) error {
	allPods, err := o.store.ListPods(ctx, clusterName, namespace)
	if err != nil {
		return fmt.Errorf("listing pods for deployment: %w", err)
	}

	for _, p := range allPods {
		var podLabels map[string]string
		_ = json.Unmarshal([]byte(p.Labels), &podLabels)
		if podLabels["torresmo.dev/deployment"] == name {
			_ = o.DeletePod(ctx, clusterName, namespace, p.Name)
		}
	}

	if err := o.store.DeleteDeployment(ctx, clusterName, namespace, name); err != nil {
		return fmt.Errorf("deleting deployment record: %w", err)
	}

	o.emitEvent(ctx, clusterName, namespace, "Deployment", name, "Normal", "Deleted", fmt.Sprintf("Deployment %q deleted", name))
	return nil
}

// --- Service methods ---

func (o *Orchestrator) ApplyService(ctx context.Context, clusterName string, svc *v1.Service) error {
	namespace := svc.Namespace
	if namespace == "" {
		namespace = "default"
	}

	if err := o.ensureNamespace(ctx, clusterName, namespace); err != nil {
		return fmt.Errorf("ensuring namespace: %w", err)
	}

	portsJSON, _ := json.Marshal(svc.Spec.Ports)
	selectorJSON, _ := json.Marshal(svc.Spec.Selector)

	svcType := svc.Spec.Type
	if svcType == "" {
		svcType = "ClusterIP"
	}

	existing, err := o.store.GetService(ctx, clusterName, namespace, svc.Name)
	if err != nil {
		existing = nil
	}

	now := time.Now().Unix()
	var createdAt int64
	if existing != nil {
		createdAt = existing.CreatedAt
	} else {
		createdAt = now
	}

	svcRec := &storage.ServiceRecord{
		Name:        svc.Name,
		ClusterName: clusterName,
		Namespace:   namespace,
		Type:        svcType,
		Ports:       string(portsJSON),
		Selector:    string(selectorJSON),
		CreatedAt:   createdAt,
		UpdatedAt:   now,
	}
	if err := o.store.SaveService(ctx, svcRec); err != nil {
		return fmt.Errorf("saving service: %w", err)
	}

	o.syncServiceDNS(ctx, clusterName)

	msg := fmt.Sprintf("Service %q applied (no backing pod yet)", svc.Name)
	if rec, err := o.store.GetService(ctx, clusterName, namespace, svc.Name); err == nil && rec.ClusterIP != "" {
		msg = fmt.Sprintf("Service %q applied, endpoint %s", svc.Name, rec.ClusterIP)
	}
	o.emitEvent(ctx, clusterName, namespace, "Service", svc.Name, "Normal", "Applied", msg)

	for _, p := range svc.Spec.Ports {
		if p.TargetPort != 0 && p.Port != p.TargetPort {
			o.emitEvent(ctx, clusterName, namespace, "Service", svc.Name, "Warning", "PortRemapUnsupported",
				fmt.Sprintf("port %d differs from targetPort %d; in-cluster clients must connect to %s:%d", p.Port, p.TargetPort, svc.Name, p.TargetPort))
		}
	}
	return nil
}

func (o *Orchestrator) ListServices(ctx context.Context, clusterName, namespace string) ([]storage.ServiceRecord, error) {
	return o.store.ListServices(ctx, clusterName, namespace)
}

func (o *Orchestrator) DeleteService(ctx context.Context, clusterName, namespace, name string) error {
	if err := o.store.DeleteService(ctx, clusterName, namespace, name); err != nil {
		return fmt.Errorf("deleting service record: %w", err)
	}

	o.syncServiceDNS(ctx, clusterName)
	o.emitEvent(ctx, clusterName, namespace, "Service", name, "Normal", "Deleted", fmt.Sprintf("Service %q deleted", name))
	return nil
}

// --- Service discovery ---

// syncServiceDNS points every service at its backing pod and rewrites the
// managed /etc/hosts section of every running pod accordingly.
//
// A service resolves to the address serving its pod's declared ports (see
// network.PodHost) and is recorded as the service's ClusterIP. Services with
// no backing pod get no entry. It is best effort: pods whose image cannot run
// the update (e.g. no shell) are skipped, and errors never fail the caller.
func (o *Orchestrator) syncServiceDNS(ctx context.Context, clusterName string) {
	services, err := o.store.ListServices(ctx, clusterName, "")
	if err != nil {
		return
	}
	pods, err := o.store.ListPods(ctx, clusterName, "")
	if err != nil {
		return
	}

	now := time.Now().Unix()
	var entries []network.DNSEntry
	for i := range services {
		svc := &services[i]
		ip := ""
		if pod := network.SelectServicePod(svc, pods); pod != nil {
			if host, err := network.PodHost(ctx, o.store, pod); err == nil {
				ip = host
			}
		}
		if svc.ClusterIP != ip {
			svc.ClusterIP = ip
			svc.UpdatedAt = now
			_ = o.store.SaveService(ctx, svc)
		}
		if ip != "" {
			entries = append(entries, network.DNSEntry{ServiceName: svc.Name, Namespace: svc.Namespace, ClusterIP: ip})
		}
	}

	for i := range pods {
		pod := &pods[i]
		if pod.Phase != "Running" || pod.ContainerID == "" {
			continue
		}
		cmd := network.HostsUpdateCommand(network.BuildHostsBlock(entries, pod.Namespace))
		_, _ = o.ExecInPod(ctx, pod, cmd, runtime.ExecOptions{})
	}
}

// --- Event methods ---

func (o *Orchestrator) ListEvents(ctx context.Context, clusterName, namespace string, limit int) ([]storage.EventRecord, error) {
	return o.store.ListEvents(ctx, clusterName, namespace, limit)
}

func (o *Orchestrator) ListEventsByResource(ctx context.Context, clusterName, kind, name string, limit int) ([]storage.EventRecord, error) {
	return o.store.ListEventsByResource(ctx, clusterName, kind, name, limit)
}

func (o *Orchestrator) emitEvent(ctx context.Context, clusterName, namespace, kind, name, eventType, reason, message string) {
	event := &storage.EventRecord{
		ClusterName: clusterName,
		Namespace:   namespace,
		Kind:        kind,
		Name:        name,
		Type:        eventType,
		Reason:      reason,
		Message:     message,
		CreatedAt:   time.Now().Unix(),
	}
	_ = o.store.SaveEvent(ctx, event)
}

// --- Manifest apply ---

func (o *Orchestrator) ApplyManifest(ctx context.Context, clusterName string, data []byte) error {
	var meta v1.TypeMeta
	if err := yaml.Unmarshal(data, &meta); err != nil {
		return fmt.Errorf("parsing manifest metadata: %w", err)
	}

	if !isSupportedAPIVersion(meta.APIVersion) {
		return fmt.Errorf("unsupported apiVersion %q; supported: torresmo.io/v1, apps/v1, v1", meta.APIVersion)
	}

	switch meta.Kind {
	case "Pod":
		var pod v1.Pod
		if err := yaml.Unmarshal(data, &pod); err != nil {
			return fmt.Errorf("parsing Pod manifest: %w", err)
		}
		return o.CreatePod(ctx, clusterName, &pod)

	case "Deployment":
		var dep v1.Deployment
		if err := yaml.Unmarshal(data, &dep); err != nil {
			return fmt.Errorf("parsing Deployment manifest: %w", err)
		}
		return o.ApplyDeployment(ctx, clusterName, &dep)

	case "Service":
		var svc v1.Service
		if err := yaml.Unmarshal(data, &svc); err != nil {
			return fmt.Errorf("parsing Service manifest: %w", err)
		}
		return o.ApplyService(ctx, clusterName, &svc)

	case "Namespace":
		var ns v1.Namespace
		if err := yaml.Unmarshal(data, &ns); err != nil {
			return fmt.Errorf("parsing Namespace manifest: %w", err)
		}
		return o.CreateNamespace(ctx, clusterName, ns.Name)

	default:
		return fmt.Errorf("unsupported kind %q", meta.Kind)
	}
}

func (o *Orchestrator) ApplyManifestFile(ctx context.Context, clusterName, path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("reading path %q: %w", path, err)
	}

	// Every manifest is applied even if an earlier one fails; all failures are returned.
	var errs []error
	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return fmt.Errorf("reading directory %q: %w", path, err)
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			ext := filepath.Ext(entry.Name())
			if ext != ".yaml" && ext != ".yml" {
				continue
			}
			if err := o.ApplyManifestFile(ctx, clusterName, filepath.Join(path, entry.Name())); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading file %q: %w", path, err)
	}

	docs := splitYAMLDocuments(data)
	for _, doc := range docs {
		doc = bytes.TrimSpace(doc)
		if len(doc) == 0 {
			continue
		}
		if err := o.ApplyManifest(ctx, clusterName, doc); err != nil {
			errs = append(errs, fmt.Errorf("applying document from %q: %w", path, err))
		}
	}
	return errors.Join(errs...)
}

func splitYAMLDocuments(data []byte) [][]byte {
	var docs [][]byte
	for _, part := range bytes.Split(data, []byte("\n---")) {
		part = bytes.TrimSpace(part)
		if len(part) > 0 {
			docs = append(docs, part)
		}
	}
	return docs
}

// --- Helpers ---

const suffixChars = "abcdefghijklmnopqrstuvwxyz0123456789"

func randomSuffix() string {
	b := make([]byte, 5)
	for i := range b {
		b[i] = suffixChars[rand.Intn(len(suffixChars))]
	}
	return string(b)
}

func mergeLabels(base, extra map[string]string) map[string]string {
	merged := make(map[string]string, len(base)+len(extra))
	for k, v := range base {
		merged[k] = v
	}
	for k, v := range extra {
		merged[k] = v
	}
	return merged
}

// labelInnerName records the container name a pod uses inside its node.
const labelInnerName = "torresmo.dev/inner-name"

// dindContainerName is the name of a pod's container inside its node. Pods in
// different namespaces may share a name, so the namespace is part of it; "_"
// cannot appear in namespace or pod names, which keeps it unambiguous.
func dindContainerName(namespace, name string) string {
	return namespace + "_" + name
}

// nodeContainerName returns the container name of a DinD pod inside its node.
// Pods created before names were namespaced have no label and use their name.
func nodeContainerName(pod *storage.PodRecord) string {
	var labels map[string]string
	_ = json.Unmarshal([]byte(pod.Labels), &labels)
	if n := labels[labelInnerName]; n != "" {
		return n
	}
	return pod.Name
}

// containerArgv returns the arguments passed to the image entrypoint: the
// container command followed by its args. Command keeps the image entrypoint
// (it replaces the image CMD), so images with a wrapper entrypoint still work.
func containerArgv(c v1.ContainerSpec) []string {
	argv := make([]string, 0, len(c.Command)+len(c.Args))
	argv = append(argv, c.Command...)
	return append(argv, c.Args...)
}

// stripDockerHeader removes the 8-byte Docker multiplexed stream header if present.
func stripDockerHeader(s string) string {
	if len(s) > 8 && (s[0] == 1 || s[0] == 2) {
		return s[8:]
	}
	return s
}

// isSupportedAPIVersion checks if the apiVersion is one we can handle.
// Accepts both Torresmo-native and standard Kubernetes apiVersions.
func isSupportedAPIVersion(apiVersion string) bool {
	switch apiVersion {
	case "torresmo.io/v1", "apps/v1", "v1", "batch/v1":
		return true
	}
	return false
}
