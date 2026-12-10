package coordinator

import (
	"context"
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

// podsOf returns the pods of one namespace from the informer cache when Run has started one for it, else from a namespaced API
// list. Callers must not modify the pods: with the cache they are shared.
func (c *Coordinator) podsOf(ctx context.Context, ns string) ([]*corev1.Pod, error) {
	c.mu.Lock()
	l := c.podListers[ns]
	if l == nil {
		l = c.podListers[metav1.NamespaceAll]
	}
	c.mu.Unlock()
	if l != nil {
		return l.Pods(ns).List(labels.Everything())
	}
	list, err := c.cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]*corev1.Pod, len(list.Items))
	for i := range list.Items {
		out[i] = &list.Items[i]
	}
	return out, nil
}

// Consumers lists the workloads that use the PVC: pods of the PVC's namespace whose volumes reference its claim, except our own
// temporary agent (identified like mount resolution does: role label AND a controller ownerRef to this PVC) and pods that have
// finished. A pod that is Pending or terminating is listed. Grouped by the pod's controller; sorted by kind then name, pods by name.
// ErrNotFound for an unknown UID, ErrDeleting for a PVC that is being deleted.
//
// ponytail: an owner of kind ReplicaSet whose pod carries a pod-template-hash label and whose name ends in "-<hash>" is reported as
// the Deployment named by the rest. That is the naming rule of the Deployment controller; it avoids granting get on replicasets
// just to look one level up. A ReplicaSet that was created by hand and happens to follow the rule is reported as a Deployment too.
func (c *Coordinator) Consumers(ctx context.Context, uid string) ([]Task, error) {
	c.mu.Lock()
	st := c.states[uid]
	var info PVCInfo
	var deleting bool
	if st != nil {
		info, deleting = st.info, st.deleting
	}
	mounts := make(map[string][]NodeMount, len(c.mounts))
	for node, s := range c.mounts {
		mounts[node] = s.mounts // snapshots are replaced, never edited in place
	}
	c.mu.Unlock()
	switch {
	case st == nil:
		return nil, ErrNotFound
	case deleting:
		return nil, ErrDeleting
	}
	pods, err := c.podsOf(ctx, info.Namespace)
	if err != nil {
		return nil, err
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: info.Namespace, Name: info.Name, UID: types.UID(info.UID)}}

	type key struct{ kind, apiVersion, name string }
	groups := map[key]*Task{}
	for _, p := range pods {
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		if src, ok := sourceOf(p, pvc); !ok || src == SourceTemporaryAgent {
			continue
		}
		k := ownerKey(p)
		g := groups[key(k)]
		if g == nil {
			g = &Task{Kind: k.kind, APIVersion: k.apiVersion, Name: k.name, Pods: []TaskPod{}}
			groups[key(k)] = g
		}
		g.Pods = append(g.Pods, taskPod(p, info, pvc, mounts[p.Spec.NodeName]))
	}
	out := make([]Task, 0, len(groups))
	for _, g := range groups {
		sort.Slice(g.Pods, func(i, j int) bool { return g.Pods[i].Name < g.Pods[j].Name })
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].APIVersion < out[j].APIVersion
	})
	return out, nil
}

type owner struct{ kind, apiVersion, name string }

// ownerKey is the task a pod belongs to: its controller, a ReplicaSet mapped back to its Deployment, or the pod itself.
func ownerKey(p *corev1.Pod) owner {
	for _, o := range p.OwnerReferences {
		if o.Controller == nil || !*o.Controller {
			continue
		}
		if o.Kind == "ReplicaSet" {
			if h := p.Labels["pod-template-hash"]; h != "" {
				if name, ok := strings.CutSuffix(o.Name, "-"+h); ok && name != "" {
					return owner{"Deployment", o.APIVersion, name}
				}
			}
		}
		return owner{o.Kind, o.APIVersion, o.Name}
	}
	return owner{"Pod", "v1", p.Name}
}

func taskPod(p *corev1.Pod, info PVCInfo, pvc *corev1.PersistentVolumeClaim, nodeMounts []NodeMount) TaskPod {
	tp := TaskPod{Name: p.Name, Node: p.Spec.NodeName, Phase: string(p.Status.Phase), Terminating: p.DeletionTimestamp != nil, Mounts: []PodMount{}}
	if p.Status.StartTime != nil {
		tp.StartedAt = p.Status.StartTime.Time
	}
	tp.Ready = slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
	volReadOnly := map[string]bool{} // volume name -> claim mounted read-only, for the volumes that are this PVC
	for _, v := range p.Spec.Volumes {
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == pvc.Name {
			volReadOnly[v.Name] = v.PersistentVolumeClaim.ReadOnly
		}
	}
	for _, c := range p.Spec.Containers { // regular containers only: init containers are gone by the time the task is working
		for _, m := range c.VolumeMounts {
			ro, ours := volReadOnly[m.Name]
			if !ours {
				continue
			}
			sub := m.SubPath
			if sub == "" {
				sub = m.SubPathExpr
			}
			tp.Mounts = append(tp.Mounts, PodMount{Container: c.Name, MountPath: m.MountPath, SubPath: sub, ReadOnly: m.ReadOnly || ro})
		}
	}
	if !info.HostPath { // the kubelet does not mount hostPath volumes under its pods directory, so there is nothing to report
		tp.Mounted = slices.ContainsFunc(nodeMounts, func(m NodeMount) bool {
			return m.PodUID == string(p.UID) && m.VolumeName == info.PVName
		})
	}
	return tp
}
