package coordinator

import (
	"context"
	"errors"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

const workers = 4

// Run watches PVCs, PVs and Pods and reconciles through a rate-limited queue keyed by PVC UID until ctx ends.
func (c *Coordinator) Run(ctx context.Context) error {
	// PVs are cluster-scoped: one informer for all of them. PVCs and Pods get one informer per watched namespace
	// (a single all-namespaces informer when no restriction is set), so RBAC can be namespaced and unwatched objects never load.
	scopes := c.cfg.WatchNamespaces
	if len(scopes) == 0 {
		scopes = []string{metav1.NamespaceAll}
	}
	var factories []informers.SharedInformerFactory
	var synced []cache.InformerSynced
	add := func(f informers.SharedInformerFactory, inf cache.SharedIndexInformer, h func(any)) error {
		_, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: h, UpdateFunc: func(_, n any) { h(n) }, DeleteFunc: h})
		synced = append(synced, inf.HasSynced)
		return err
	}
	pvf := informers.NewSharedInformerFactory(c.cs, 0)
	factories = append(factories, pvf)
	if err := add(pvf, pvf.Core().V1().PersistentVolumes().Informer(), c.onPV); err != nil {
		return err
	}
	listers := map[string]corev1listers.PodLister{}
	for _, ns := range scopes {
		f := informers.NewSharedInformerFactoryWithOptions(c.cs, 0, informers.WithNamespace(ns))
		factories = append(factories, f)
		listers[ns] = f.Core().V1().Pods().Lister()
		if err := add(f, f.Core().V1().PersistentVolumeClaims().Informer(), c.onPVC); err != nil {
			return err
		}
		if err := add(f, f.Core().V1().Pods().Informer(), c.onPod); err != nil {
			return err
		}
	}
	for _, f := range factories {
		f.Start(ctx.Done())
	}
	if !cache.WaitForCacheSync(ctx.Done(), synced...) {
		return errors.New("coordinator: informer caches did not sync")
	}
	c.mu.Lock()
	c.podListers = listers // Consumers reads pods from the cache from now on, and from the API again once Run has ended
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.podListers = nil
		c.mu.Unlock()
	}()
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				uid, shutdown := c.queue.Get()
				if shutdown {
					return
				}
				if err := c.Reconcile(ctx, uid); err != nil && ctx.Err() == nil {
					c.queue.AddRateLimited(uid)
				} else {
					c.queue.Forget(uid)
				}
				c.queue.Done(uid)
			}
		}()
	}
	go func() { // tombstones: no event ever touches a deleted PVC again, so a timer forgets them
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.PruneTombstones()
			}
		}
	}()
	<-ctx.Done()
	c.queue.ShutDown()
	wg.Wait()
	for _, f := range factories {
		f.Shutdown()
	}
	return nil
}

func unwrap(obj any) any {
	if t, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		return t.Obj
	}
	return obj
}

func (c *Coordinator) onPVC(obj any) {
	pvc, ok := unwrap(obj).(*corev1.PersistentVolumeClaim)
	if !ok {
		return
	}
	uid := string(pvc.UID)
	c.mu.Lock()
	c.keys[uid] = [2]string{pvc.Namespace, pvc.Name}
	c.byName[pvc.Namespace+"/"+pvc.Name] = uid
	c.mu.Unlock()
	c.queue.Add(uid)
}

func (c *Coordinator) onPV(obj any) {
	if pv, ok := unwrap(obj).(*corev1.PersistentVolume); ok && pv.Spec.ClaimRef != nil {
		c.queue.Add(string(pv.Spec.ClaimRef.UID))
	}
}

// onPod queues the PVCs a pod touches: the one named by an agent's label, and every claim it mounts.
func (c *Coordinator) onPod(obj any) {
	pod, ok := unwrap(obj).(*corev1.Pod)
	if !ok {
		return
	}
	if uid := pod.Labels[labelUID]; uid != "" && pod.Labels[labelRole] == roleAgent {
		c.queue.Add(uid)
	}
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim == nil {
			continue
		}
		c.mu.Lock()
		uid := c.byName[pod.Namespace+"/"+v.PersistentVolumeClaim.ClaimName]
		c.mu.Unlock()
		if uid != "" {
			c.queue.Add(uid)
		}
	}
}
