package orchestrator

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/torresmo-dev/torresmo/internal/profile"
	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"

	"gopkg.in/yaml.v3"
)

var nameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Orchestrator manages pods, deployments, services and namespaces within a cluster.
type Orchestrator struct {
	runtime runtime.ContainerRuntime
	store   storage.Store
}

func New(rt runtime.ContainerRuntime, store storage.Store) *Orchestrator {
	return &Orchestrator{runtime: rt, store: store}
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
	if err := o.removeNamespaceRelays(ctx, clusterName, name); err != nil {
		return err
	}
	if err := o.removeNamespaceNetwork(ctx, clusterName, name); err != nil {
		return err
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

// CreatePod runs a pod as a container on the host runtime, attached to the
// cluster's environment network and to its namespace's network, with the
// names of the services selecting it as network aliases.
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
	container := pod.Spec.Containers[0]

	nsNet, err := o.ensureNamespaceNetwork(ctx, clusterName, namespace)
	if err != nil {
		return err
	}
	envNet := network.NetworkName(clusterName)

	if exists, _ := o.runtime.ImageExists(ctx, container.Image); !exists {
		if err := o.runtime.PullImage(ctx, container.Image); err != nil {
			return fmt.Errorf("pulling image %q for pod %q: %w", container.Image, pod.Name, err)
		}
	}

	var envVars []string
	for _, e := range container.Env {
		envVars = append(envVars, e.Name+"="+e.Value)
	}

	// User labels first, so they cannot override the ones Torresmo relies on.
	labels := make(map[string]string, len(pod.Labels)+4)
	for k, v := range pod.Labels {
		labels[k] = v
	}
	labels["torresmo.dev/managed"] = "true"
	labels["torresmo.dev/cluster"] = clusterName
	labels["torresmo.dev/namespace"] = namespace
	labels["torresmo.dev/pod"] = pod.Name
	labels[labelSpecHash] = podSpecHash(pod)

	cpu, mem := o.podLimits(ctx, clusterName)

	// Ports are not published on the host: `torresmo proxy` reaches pods
	// through the environment network.
	cID, err := o.runtime.CreateContainer(ctx, &runtime.ContainerConfig{
		Name:      network.PodContainerName(clusterName, namespace, pod.Name),
		Image:     container.Image,
		Command:   containerArgv(container),
		Env:       envVars,
		Labels:    labels,
		Networks:  []string{envNet, nsNet},
		Endpoints: o.podEndpoints(ctx, clusterName, namespace, pod.Name, pod.Labels),
		CPULimit:  cpu,
		MemLimit:  mem,
	})
	if err != nil {
		return fmt.Errorf("creating container for pod %q: %w", pod.Name, err)
	}

	if err := o.runtime.StartContainer(ctx, cID); err != nil {
		_ = o.runtime.RemoveContainer(context.Background(), cID, true)
		return fmt.Errorf("starting container for pod %q: %w", pod.Name, err)
	}

	var podIP string
	if detail, err := o.runtime.InspectContainer(ctx, cID); err == nil {
		podIP = detail.NetworkSettings.Networks[envNet].IPAddress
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
		Node:        LocalNode,
		PodIP:       podIP,
		Labels:      string(labelsJSON),
		Env:         string(envJSON),
		Ports:       string(portsJSON),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := o.store.SavePod(ctx, podRec); err != nil {
		_ = o.runtime.RemoveContainer(context.Background(), cID, true)
		return fmt.Errorf("saving pod record: %w", err)
	}

	o.refreshServiceEndpoints(ctx, clusterName)
	o.emitEvent(ctx, clusterName, namespace, "Pod", pod.Name, "Normal", "Started", fmt.Sprintf("Pod started with IP %s", podIP))
	return nil
}

// podLimits returns the CPU and memory limits of the cluster's profile, which
// apply to each pod. Unknown clusters or profiles get no limits.
func (o *Orchestrator) podLimits(ctx context.Context, clusterName string) (float64, int64) {
	cl, err := o.store.GetCluster(ctx, clusterName)
	if err != nil {
		return 0, 0
	}
	p, err := profile.Get(cl.Profile)
	if err != nil {
		return 0, 0
	}
	return p.CPU, p.Memory
}

// labelSpecHash records what a pod was created from, so re-applying an
// unchanged pod can be a no-op.
const labelSpecHash = "torresmo.dev/spec-hash"

func podSpecHash(pod *v1.Pod) string {
	data, _ := json.Marshal(struct {
		Labels map[string]string `json:"labels"`
		Spec   v1.PodSpec        `json:"spec"`
	}{pod.Labels, pod.Spec})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

// ApplyPod creates a pod, or brings an existing one in line with the
// manifest: an unchanged pod whose container exists is left alone; otherwise
// the pod is recreated (a container's spec cannot change in place).
func (o *Orchestrator) ApplyPod(ctx context.Context, clusterName string, pod *v1.Pod) error {
	namespace := pod.Namespace
	if namespace == "" {
		namespace = "default"
	}
	existing, err := o.store.GetPod(ctx, clusterName, namespace, pod.Name)
	if err != nil {
		return o.CreatePod(ctx, clusterName, pod)
	}
	if existing.ContainerID != "" {
		if d, err := o.runtime.InspectContainer(ctx, existing.ContainerID); err == nil && d.Labels[labelSpecHash] == podSpecHash(pod) {
			return nil
		}
	}
	if err := o.DeletePod(ctx, clusterName, namespace, pod.Name); err != nil {
		return fmt.Errorf("replacing pod %q: %w", pod.Name, err)
	}
	if err := o.CreatePod(ctx, clusterName, pod); err != nil {
		return err
	}
	o.emitEvent(ctx, clusterName, namespace, "Pod", pod.Name, "Normal", "Replaced", "Pod recreated from a changed manifest")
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

// podStopGrace is how long, in seconds, a pod's process gets to exit after
// SIGTERM before it is killed. It is short: processes that ignore SIGTERM
// (sleep or a shell as PID 1, common in test pods) would otherwise make every
// delete and every re-apply wait the runtime's default 10 seconds per pod.
const podStopGrace = 3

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

	if pod.ContainerID != "" {
		_ = o.runtime.StopContainer(ctx, pod.ContainerID, podStopGrace)
		if err := o.runtime.RemoveContainer(ctx, pod.ContainerID, true); err != nil && !isNoSuchContainer(err.Error()) {
			return fmt.Errorf("removing pod %q: %w", name, err)
		}
	}

	if err := o.store.DeletePod(ctx, clusterName, namespace, name); err != nil {
		return fmt.Errorf("deleting pod record: %w", err)
	}

	o.refreshServiceEndpoints(ctx, clusterName)
	o.emitEvent(ctx, clusterName, namespace, "Pod", name, "Normal", "Deleted", fmt.Sprintf("Pod %q deleted", name))
	return nil
}

func isNoSuchContainer(msg string) bool {
	msg = strings.ToLower(msg)
	return strings.Contains(msg, "no such container") || strings.Contains(msg, "not found")
}

// ExecInPod executes a command in a pod's container.
func (o *Orchestrator) ExecInPod(ctx context.Context, pod *storage.PodRecord, cmd []string, opts runtime.ExecOptions) (*runtime.ExecResult, error) {
	return o.runtime.ExecInContainer(ctx, pod.ContainerID, cmd, opts)
}

// LogsFromPod returns the logs of a pod's container.
func (o *Orchestrator) LogsFromPod(ctx context.Context, pod *storage.PodRecord, logOpts runtime.LogOptions) (io.ReadCloser, error) {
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
		// A changed pod template (image, command, env, ports) or selector
		// replaces the pods; otherwise only the replica count is reconciled.
		// Pods are replaced all at once: a local environment needs no rolling update.
		rolled := 0
		if existing.Template != string(templateJSON) || existing.Selector != string(selectorJSON) {
			n, err := o.deleteDeploymentPods(ctx, clusterName, namespace, dep.Name)
			if err != nil {
				return fmt.Errorf("replacing the pods of deployment %q: %w", dep.Name, err)
			}
			rolled = n
		}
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

		msg := fmt.Sprintf("Deployment %q updated to %d replicas", dep.Name, replicas)
		if rolled > 0 {
			msg = fmt.Sprintf("Deployment %q updated: its pod template changed, %d pods replaced with %d", dep.Name, rolled, replicas)
		}
		o.emitEvent(ctx, clusterName, namespace, "Deployment", dep.Name, "Normal", "Updated", msg)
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

// DeleteDeployment removes a deployment and its pods. If a pod cannot be
// removed the deployment is kept, so the command can be retried.
func (o *Orchestrator) DeleteDeployment(ctx context.Context, clusterName, namespace, name string) error {
	if _, err := o.store.GetDeployment(ctx, clusterName, namespace, name); err != nil {
		return fmt.Errorf("deployment %q: %w", name, ErrNotFound)
	}
	if _, err := o.deleteDeploymentPods(ctx, clusterName, namespace, name); err != nil {
		return err
	}

	if err := o.store.DeleteDeployment(ctx, clusterName, namespace, name); err != nil {
		return fmt.Errorf("deleting deployment record: %w", err)
	}

	o.emitEvent(ctx, clusterName, namespace, "Deployment", name, "Normal", "Deleted", fmt.Sprintf("Deployment %q deleted", name))
	return nil
}

// deleteDeploymentPods removes every pod of a deployment and returns how many.
func (o *Orchestrator) deleteDeploymentPods(ctx context.Context, clusterName, namespace, name string) (int, error) {
	pods, err := o.store.ListPods(ctx, clusterName, namespace)
	if err != nil {
		return 0, fmt.Errorf("listing pods for deployment: %w", err)
	}
	var errs []error
	n := 0
	for _, p := range pods {
		var podLabels map[string]string
		_ = json.Unmarshal([]byte(p.Labels), &podLabels)
		if podLabels["torresmo.dev/deployment"] != name {
			continue
		}
		if err := o.DeletePod(ctx, clusterName, namespace, p.Name); err != nil {
			errs = append(errs, err)
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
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

	// The pods' names change first, so names never point at two places for
	// long: a relay takes over the service names, or gives them back.
	o.syncServiceAliases(ctx, clusterName, namespace)
	relayErr := o.syncServiceRelay(ctx, clusterName, svcRec)
	o.refreshServiceEndpoints(ctx, clusterName)
	if relayErr != nil {
		return relayErr
	}

	msg := fmt.Sprintf("Service %q applied (no backing pod yet)", svc.Name)
	pods, _ := o.store.ListPods(ctx, clusterName, namespace)
	if rec, err := o.store.GetService(ctx, clusterName, namespace, svc.Name); err == nil && rec.ClusterIP != "" &&
		network.SelectServicePod(rec, pods) != nil {
		msg = fmt.Sprintf("Service %q applied, endpoint %s", svc.Name, rec.ClusterIP)
	}
	o.emitEvent(ctx, clusterName, namespace, "Service", svc.Name, "Normal", "Applied", msg)
	return nil
}

func (o *Orchestrator) ListServices(ctx context.Context, clusterName, namespace string) ([]storage.ServiceRecord, error) {
	return o.store.ListServices(ctx, clusterName, namespace)
}

func (o *Orchestrator) DeleteService(ctx context.Context, clusterName, namespace, name string) error {
	if _, err := o.store.GetService(ctx, clusterName, namespace, name); err != nil {
		return fmt.Errorf("service %q: %w", name, ErrNotFound)
	}
	if err := o.removeServiceRelay(ctx, clusterName, namespace, name); err != nil {
		return err
	}
	if err := o.store.DeleteService(ctx, clusterName, namespace, name); err != nil {
		return fmt.Errorf("deleting service record: %w", err)
	}

	o.syncServiceAliases(ctx, clusterName, namespace)
	o.emitEvent(ctx, clusterName, namespace, "Service", name, "Normal", "Deleted", fmt.Sprintf("Service %q deleted", name))
	return nil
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
		return o.ApplyPod(ctx, clusterName, &pod)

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

// containerArgv returns the arguments passed to the image entrypoint: the
// container command followed by its args. Command keeps the image entrypoint
// (it replaces the image CMD), so images with a wrapper entrypoint still work.
func containerArgv(c v1.ContainerSpec) []string {
	argv := make([]string, 0, len(c.Command)+len(c.Args))
	argv = append(argv, c.Command...)
	return append(argv, c.Args...)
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
