package snapshot

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	v1 "github.com/torresmo-dev/torresmo/api/v1"
	"github.com/torresmo-dev/torresmo/internal/addon"
	"github.com/torresmo-dev/torresmo/internal/cluster"
	"github.com/torresmo-dev/torresmo/internal/orchestrator"
	"github.com/torresmo-dev/torresmo/internal/storage"
)

// Restorer recreates the resources recorded in a snapshot.
//
// A snapshot holds configuration (namespaces, addons with their version and
// config, deployments, services and standalone pods), not the data inside
// containers. Restoring is additive: what is missing is created, what already
// exists is left as is, and resources created after the snapshot are kept.
type Restorer struct {
	Store    storage.Store
	Orch     *orchestrator.Orchestrator
	Addons   *addon.Registry
	Clusters *cluster.Manager
}

// RestoreReport summarizes a restore.
type RestoreReport struct {
	Cluster        string
	CreatedCluster bool
	Restored       []string // "kind/namespace/name" created or updated
	Existing       []string // already present, left untouched
	Failed         []error
	Untouched      int // resources in the cluster that are not in the snapshot
}

// Restore restores snap into targetCluster (the snapshot's cluster when empty),
// creating the cluster if it does not exist.
func (r *Restorer) Restore(ctx context.Context, snap *Snapshot, targetCluster string) (*RestoreReport, error) {
	name := targetCluster
	if name == "" {
		name = snap.ClusterName
	}
	rep := &RestoreReport{Cluster: name}

	if _, err := r.Store.GetCluster(ctx, name); err != nil {
		if err := r.Clusters.CreateCluster(ctx, name, snap.Cluster.Profile, ""); err != nil {
			return nil, fmt.Errorf("creating cluster %q: %w", name, err)
		}
		rep.CreatedCluster = true
	}

	for _, ns := range snap.Namespaces {
		if _, err := r.Store.GetNamespace(ctx, name, ns.Name); err == nil {
			continue
		}
		if err := r.Orch.CreateNamespace(ctx, name, ns.Name); err != nil && !strings.Contains(err.Error(), "already exists") {
			rep.fail("namespace", "", ns.Name, err)
		}
	}

	r.restoreAddons(ctx, snap, name, rep)
	addonServices := map[string]bool{}
	for _, a := range snap.Addons {
		addonServices[a.Namespace+"/"+a.Name] = true
	}

	for i := range snap.Services {
		svc := &snap.Services[i]
		if addonServices[svc.Namespace+"/"+svc.Name] {
			continue // recreated by its addon
		}
		r.restoreService(ctx, svc, name, rep)
	}
	for i := range snap.Deployments {
		r.restoreDeployment(ctx, &snap.Deployments[i], name, rep)
	}
	for i := range snap.Pods {
		r.restorePod(ctx, &snap.Pods[i], name, rep)
	}

	rep.Untouched = r.countExtras(ctx, snap, name)
	return rep, nil
}

func (rep *RestoreReport) fail(kind, ns, name string, err error) {
	rep.Failed = append(rep.Failed, fmt.Errorf("%s %s: %w", kind, ref(ns, name), err))
}

func ref(ns, name string) string {
	if ns == "" {
		return name
	}
	return ns + "/" + name
}

func (r *Restorer) restoreAddons(ctx context.Context, snap *Snapshot, clusterName string, rep *RestoreReport) {
	current, _ := r.Addons.List(ctx, clusterName) // phases derived from the pods
	for _, a := range snap.Addons {
		if a.Phase == "Failed" {
			continue // it was not working when the snapshot was taken
		}
		id := "addon/" + ref(a.Namespace, a.Name)
		if addonRunning(current, a) {
			rep.Existing = append(rep.Existing, id)
			continue
		}
		var config map[string]string
		var args []string
		_ = json.Unmarshal([]byte(a.Config), &config)
		_ = json.Unmarshal([]byte(a.Args), &args)
		if err := r.Addons.Install(ctx, a.Name, addon.InstallOptions{
			ClusterName: clusterName, Namespace: a.Namespace, Version: a.Version, Config: config, Args: args,
		}); err != nil {
			rep.fail("addon", a.Namespace, a.Name, err)
			continue
		}
		rep.Restored = append(rep.Restored, id)
	}
}

func addonRunning(recs []storage.AddonRecord, a storage.AddonRecord) bool {
	for _, r := range recs {
		if r.Name == a.Name && r.Namespace == a.Namespace {
			return r.Phase == "Running"
		}
	}
	return false
}

func (r *Restorer) restoreService(ctx context.Context, svc *storage.ServiceRecord, clusterName string, rep *RestoreReport) {
	id := "service/" + ref(svc.Namespace, svc.Name)
	if _, err := r.Store.GetService(ctx, clusterName, svc.Namespace, svc.Name); err == nil {
		rep.Existing = append(rep.Existing, id)
		return
	}
	var ports []v1.ServicePort
	var selector map[string]string
	_ = json.Unmarshal([]byte(svc.Ports), &ports)
	_ = json.Unmarshal([]byte(svc.Selector), &selector)
	err := r.Orch.ApplyService(ctx, clusterName, &v1.Service{
		TypeMeta:   v1.TypeMeta{APIVersion: "torresmo.io/v1", Kind: "Service"},
		ObjectMeta: v1.ObjectMeta{Name: svc.Name, Namespace: svc.Namespace},
		Spec:       v1.ServiceSpec{Type: svc.Type, Ports: ports, Selector: selector},
	})
	if err != nil {
		rep.fail("service", svc.Namespace, svc.Name, err)
		return
	}
	rep.Restored = append(rep.Restored, id)
}

func (r *Restorer) restoreDeployment(ctx context.Context, d *storage.DeploymentRecord, clusterName string, rep *RestoreReport) {
	id := "deployment/" + ref(d.Namespace, d.Name)
	var spec v1.PodSpec
	var labels, selector map[string]string
	if err := json.Unmarshal([]byte(d.Template), &spec); err != nil {
		rep.fail("deployment", d.Namespace, d.Name, fmt.Errorf("reading template: %w", err))
		return
	}
	_ = json.Unmarshal([]byte(d.Labels), &labels)
	_ = json.Unmarshal([]byte(d.Selector), &selector)

	if existing, err := r.Store.GetDeployment(ctx, clusterName, d.Namespace, d.Name); err == nil &&
		existing.Replicas == d.Replicas && r.runningReplicas(ctx, clusterName, d) == d.Replicas {
		rep.Existing = append(rep.Existing, id)
		return
	}
	// ApplyDeployment creates the deployment, or scales it back to the snapshot's replica count.
	err := r.Orch.ApplyDeployment(ctx, clusterName, &v1.Deployment{
		TypeMeta:   v1.TypeMeta{APIVersion: "torresmo.io/v1", Kind: "Deployment"},
		ObjectMeta: v1.ObjectMeta{Name: d.Name, Namespace: d.Namespace, Labels: labels},
		Spec: v1.DeploymentSpec{
			Replicas: d.Replicas,
			Template: v1.PodTemplate{ObjectMeta: v1.ObjectMeta{Labels: selector}, Spec: spec},
		},
	})
	if err != nil {
		rep.fail("deployment", d.Namespace, d.Name, err)
		return
	}
	rep.Restored = append(rep.Restored, id)
}

// runningReplicas counts the deployment's pods that are actually running (the
// stored ready count is not updated when a pod disappears).
func (r *Restorer) runningReplicas(ctx context.Context, clusterName string, d *storage.DeploymentRecord) int {
	pods, err := r.Orch.ListPods(ctx, clusterName, d.Namespace)
	if err != nil {
		return 0
	}
	n := 0
	for _, p := range pods {
		var labels map[string]string
		_ = json.Unmarshal([]byte(p.Labels), &labels)
		if labels["torresmo.dev/deployment"] == d.Name && p.Phase == "Running" {
			n++
		}
	}
	return n
}

// internalPodLabels were set by Torresmo before v0.9 on pods placed inside
// nodes; snapshots taken then still carry them, and they must not be copied.
var internalPodLabels = []string{"torresmo.dev/dind", "torresmo.dev/dind-node", "torresmo.dev/inner-name"}

func (r *Restorer) restorePod(ctx context.Context, p *storage.PodRecord, clusterName string, rep *RestoreReport) {
	var labels map[string]string
	_ = json.Unmarshal([]byte(p.Labels), &labels)
	if labels["torresmo.dev/deployment"] != "" || labels["torresmo.dev/addon"] != "" {
		return // recreated by its deployment or addon
	}
	if p.Phase != "Running" && p.Phase != "Pending" {
		return
	}
	id := "pod/" + ref(p.Namespace, p.Name)
	if _, err := r.Store.GetPod(ctx, clusterName, p.Namespace, p.Name); err == nil {
		rep.Existing = append(rep.Existing, id)
		return
	}
	for _, l := range internalPodLabels {
		delete(labels, l)
	}
	var command []string
	var env []v1.EnvVar
	var ports []v1.PortSpec
	_ = json.Unmarshal([]byte(p.Command), &command)
	_ = json.Unmarshal([]byte(p.Env), &env)
	_ = json.Unmarshal([]byte(p.Ports), &ports)

	err := r.Orch.CreatePod(ctx, clusterName, &v1.Pod{
		TypeMeta:   v1.TypeMeta{APIVersion: "torresmo.io/v1", Kind: "Pod"},
		ObjectMeta: v1.ObjectMeta{Name: p.Name, Namespace: p.Namespace, Labels: labels},
		Spec: v1.PodSpec{Containers: []v1.ContainerSpec{{
			Name: p.Name, Image: p.Image, Command: command, Env: env, Ports: ports,
		}}},
	})
	if err != nil {
		rep.fail("pod", p.Namespace, p.Name, err)
		return
	}
	rep.Restored = append(rep.Restored, id)
}

// countExtras counts top-level resources in the cluster that are not in the snapshot.
func (r *Restorer) countExtras(ctx context.Context, snap *Snapshot, clusterName string) int {
	known := map[string]bool{}
	for _, a := range snap.Addons {
		known["addon/"+a.Namespace+"/"+a.Name] = true
	}
	for _, d := range snap.Deployments {
		known["deployment/"+d.Namespace+"/"+d.Name] = true
	}
	for _, s := range snap.Services {
		known["service/"+s.Namespace+"/"+s.Name] = true
	}
	extras := 0
	if addons, err := r.Store.ListAddons(ctx, clusterName); err == nil {
		for _, a := range addons {
			if !known["addon/"+a.Namespace+"/"+a.Name] {
				extras++
			}
		}
	}
	if deps, err := r.Store.ListDeployments(ctx, clusterName, ""); err == nil {
		for _, d := range deps {
			if !known["deployment/"+d.Namespace+"/"+d.Name] {
				extras++
			}
		}
	}
	return extras
}
