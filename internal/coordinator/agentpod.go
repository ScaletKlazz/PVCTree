package coordinator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// agentName is deterministic per PVC UID, so a PVC has at most one temporary agent. The pod and its token secret share it.
func agentName(uid string) string { return "pvc-attacher-" + uidHash(uid) }

// legacyAgentName is the name builds before the rename used; such pods are replaced (see removeLegacyAgent).
// ponytail: kept for the migration only; drop once no cluster runs a pvcgw-* agent.
func legacyAgentName(uid string) string { return "pvcgw-" + uidHash(uid) }

func uidHash(uid string) string {
	h := sha256.Sum256([]byte(uid))
	return hex.EncodeToString(h[:])[:10]
}

// removeLegacyAgent deletes a temporary agent and its secrets left under the old pvcgw-<hash> name, if it is ours.
// Its route is revoked by the caller; the PVC gets a pvc-attacher-* agent through the normal path.
func (c *Coordinator) removeLegacyAgent(ctx context.Context, ns, uid string) (bool, error) {
	name := legacyAgentName(uid)
	pod, err := c.cs.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if pod.Labels[labelRole] != roleAgent || pod.Labels[labelUID] != uid {
		return false, nil // not ours: leave it
	}
	if pod.DeletionTimestamp == nil {
		if err := c.cs.CoreV1().Pods(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	secrets := []string{name}
	for _, src := range c.cfg.ImagePullSecrets {
		secrets = append(secrets, name+"-pull-"+src)
	}
	for _, s := range secrets {
		if err := c.cs.CoreV1().Secrets(ns).Delete(ctx, s, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	c.cfg.Logf("coordinator: replaced the legacy agent pod %s/%s with %s", ns, name, agentName(uid))
	return true, nil
}

func agentLabels(uid string) map[string]string {
	return map[string]string{labelApp: appAgent, labelRole: roleAgent, labelUID: uid}
}

func ownerRef(pvc *corev1.PersistentVolumeClaim) metav1.OwnerReference {
	yes, no := true, false
	// BlockOwnerDeletion stays false: setting it would require update rights on persistentvolumeclaims/finalizers.
	return metav1.OwnerReference{APIVersion: "v1", Kind: "PersistentVolumeClaim", Name: pvc.Name, UID: pvc.UID, Controller: &yes, BlockOwnerDeletion: &no}
}

// pullSecretName is the copy of pull secret src in a PVC's namespace. It carries the PVC UID prefix so two PVCs in one
// namespace never share (and one never deletes) a copy.
func pullSecretName(uid, src string) string { return agentName(uid) + "-pull-" + src }

// pullSecrets returns the imagePullSecrets for a pod in the PVC's namespace and, when it differs from the gateway's,
// creates the copies first. A source secret that is missing or not a dockerconfigjson fails the attempt: the pod would only
// sit in ImagePullBackOff.
func (c *Coordinator) pullSecrets(ctx context.Context, pvc *corev1.PersistentVolumeClaim) ([]corev1.LocalObjectReference, error) {
	var refs []corev1.LocalObjectReference
	for _, src := range c.cfg.ImagePullSecrets {
		if c.cfg.Namespace == "" || c.cfg.Namespace == pvc.Namespace {
			refs = append(refs, corev1.LocalObjectReference{Name: src})
			continue
		}
		orig, err := c.cs.CoreV1().Secrets(c.cfg.Namespace).Get(ctx, src, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("image pull secret %s/%s: %w", c.cfg.Namespace, src, err)
		}
		if orig.Type != corev1.SecretTypeDockerConfigJson || len(orig.Data[corev1.DockerConfigJsonKey]) == 0 {
			return nil, fmt.Errorf("image pull secret %s/%s is not a non-empty %s secret", c.cfg.Namespace, src, corev1.SecretTypeDockerConfigJson)
		}
		cp := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: pvc.Namespace, Name: pullSecretName(string(pvc.UID), src), Labels: agentLabels(string(pvc.UID)),
				OwnerReferences: []metav1.OwnerReference{ownerRef(pvc)}},
			Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{corev1.DockerConfigJsonKey: orig.Data[corev1.DockerConfigJsonKey]},
		}
		// ponytail: an existing copy is kept as is; a rotated source secret reaches new agents only after the old copy is gone.
		if _, err := c.cs.CoreV1().Secrets(pvc.Namespace).Create(ctx, cp, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("copy image pull secret %s: %w", src, err)
		}
		refs = append(refs, corev1.LocalObjectReference{Name: cp.Name})
	}
	return refs, nil
}

// agentSecret holds the per-PVC derived token secret, next to the pod because a pod cannot reference a
// Secret in another namespace.
func agentSecret(pvc *corev1.PersistentVolumeClaim, data []byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: pvc.Namespace, Name: agentName(string(pvc.UID)), Labels: agentLabels(string(pvc.UID)),
			OwnerReferences: []metav1.OwnerReference{ownerRef(pvc)}},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{"agent-token-secret": data},
	}
}

func (c *Coordinator) agentPod(pvc *corev1.PersistentVolumeClaim, info PVCInfo) *corev1.Pod {
	f, t := false, true
	uid, name := info.UID, agentName(info.UID)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: pvc.Namespace, Name: name, Labels: agentLabels(uid), OwnerReferences: []metav1.OwnerReference{ownerRef(pvc)}},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: &f,
			Containers: []corev1.Container{{
				Name: "agent", Image: c.cfg.AgentImage, Args: []string{"--mode=volume"},
				Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: int32(c.cfg.AgentPort)}},
				Env: []corev1.EnvVar{
					{Name: "PVCGW_LISTEN", Value: fmt.Sprintf(":%d", c.cfg.AgentPort)},
					{Name: "PVCGW_VOLUME_UID", Value: uid},
					{Name: "PVCGW_VOLUME_PATH", Value: "/data"},
					{Name: "PVCGW_AGENT_TOKEN_SECRET", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: "agent-token-secret"}}},
				},
				VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data", ReadOnly: info.ReadOnly}},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("20m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
				},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser: new(int64), AllowPrivilegeEscalation: &f, ReadOnlyRootFilesystem: &t,
					Capabilities:   &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}, Add: []corev1.Capability{"DAC_OVERRIDE", "DAC_READ_SEARCH", "FOWNER", "CHOWN"}},
					SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
				},
			}},
			Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name, ReadOnly: info.ReadOnly}}}},
		},
	}
}

// createAgent creates the token secret and the pod, unless the quota is full. Pending and Terminating
// pods count. A failed attempt counts toward MaxCreateRetries and is returned so the queue retries with backoff.
func (c *Coordinator) createAgent(ctx context.Context, st *pvcState, pvc *corev1.PersistentVolumeClaim, info PVCInfo, wl []*corev1.Pod) error {
	pods, err := c.cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{LabelSelector: labelRole + "=" + roleAgent})
	if err != nil {
		return err
	}
	total, inNS := len(pods.Items), 0
	for i := range pods.Items {
		if pods.Items[i].Namespace == info.Namespace {
			inNS++
		}
	}
	if (c.cfg.MaxActive > 0 && total >= c.cfg.MaxActive) || (c.cfg.MaxPerNamespace > 0 && inNS >= c.cfg.MaxPerNamespace) {
		c.update(st, func() { st.quota = true })
		c.setAccess(st, AccessWaiting)
		return nil
	}
	secret := DeriveAgentSecret(c.cfg.TokenSecret, info.UID)
	if secret == nil { // master secret too short: fail closed
		c.update(st, func() { st.failures = c.cfg.MaxCreateRetries })
		c.setAccess(st, AccessUnavailable)
		return nil
	}
	fail := func(err error) error {
		c.update(st, func() { st.failures++ })
		if st.failures >= c.cfg.MaxCreateRetries {
			c.setAccess(st, AccessUnavailable)
		} else {
			c.setAccess(st, AccessAgentStarting)
		}
		return err
	}
	// ponytail: an existing secret is kept as is; rotating the master secret needs the agent pod recreated.
	if _, err := c.cs.CoreV1().Secrets(info.Namespace).Create(ctx, agentSecret(pvc, secret), metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fail(fmt.Errorf("create agent secret: %w", err))
	}
	pod := c.agentPod(pvc, info)
	var perr error
	if pod.Spec.ImagePullSecrets, perr = c.pullSecrets(ctx, pvc); perr != nil {
		return fail(perr)
	}
	if err := c.place(ctx, pod, info, wl); err != nil {
		if errors.Is(err, errNoHostPathNode) { // not a failure: the workload pod is not scheduled yet
			c.update(st, func() { st.reason = "waiting for the workload pod to be scheduled (hostPath volume)" })
			c.setAccess(st, AccessWaiting)
			return nil
		}
		return err
	}
	if _, err := c.cs.CoreV1().Pods(info.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fail(fmt.Errorf("create agent pod: %w", err))
	}
	c.update(st, func() { st.podStart = c.now() })
	c.setAccess(st, AccessAgentStarting)
	c.later(info.UID, c.cfg.StartupTimeout)
	return nil
}

// deleteAgent removes the temporary agent pod and its secret. Only objects carrying our labels for this UID are touched.
// The secret needs no Get: its name is deterministic and RBAC allows create/delete only.
func (c *Coordinator) deleteAgent(ctx context.Context, ns, uid string) error {
	name := agentName(uid)
	pod, err := c.cs.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return nil // no pod: the secret is deleted with it or never existed
	case err != nil:
		return err
	case pod.Labels[labelRole] != roleAgent || pod.Labels[labelUID] != uid:
		return nil
	}
	if pod.DeletionTimestamp == nil {
		if err := c.cs.CoreV1().Pods(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	for _, s := range slices.Concat([]string{name}, c.pullCopyNames(uid)) {
		if err := c.cs.CoreV1().Secrets(ns).Delete(ctx, s, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// pullCopyNames are the names of the pull secret copies in a PVC's namespace (empty when pods reference the originals).
func (c *Coordinator) pullCopyNames(uid string) (out []string) {
	for _, src := range c.cfg.ImagePullSecrets {
		out = append(out, pullSecretName(uid, src))
	}
	return
}

// placeHostPath: the data exists on one node only. The PV's nodeAffinity names it (local-path sets it); otherwise it is
// the node of the most recent workload pod that is scheduled and not finished (a terminating pod's node still holds the
// data). If a workload pod exists but none is scheduled yet, errNoHostPathNode makes the caller wait, because an unpinned
// agent could land on a node without the data. With no workload pod at all nothing says where the data is: not pinned.
func (c *Coordinator) placeHostPath(ctx context.Context, pod *corev1.Pod, info PVCInfo, wl []*corev1.Pod) error {
	if pv, err := c.cs.CoreV1().PersistentVolumes().Get(ctx, info.PVName, metav1.GetOptions{}); err == nil {
		if na := pv.Spec.NodeAffinity; na != nil && na.Required != nil {
			pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: na.Required.DeepCopy()}}
			return nil
		}
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	var node *corev1.Pod
	unscheduled := false
	for _, p := range wl {
		if finished(p) {
			continue
		}
		if p.Spec.NodeName == "" {
			unscheduled = true
			continue
		}
		if node == nil || p.CreationTimestamp.After(node.CreationTimestamp.Time) {
			node = p
		}
	}
	if node == nil {
		if unscheduled {
			return errNoHostPathNode
		}
		return nil
	}
	pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
		NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{
			{Key: "kubernetes.io/hostname", Operator: corev1.NodeSelectorOpIn, Values: []string{node.Spec.NodeName}}}}}}}}
	return nil
}

var errNoHostPathNode = errors.New("hostPath volume: no node known yet")

// place decides where the temporary agent runs. The volume has no workload pod when this is called.
// 1) the node of an attached VolumeAttachment (the last workload pod just left and the volume is not detached yet;
// only for single-node volumes, a multi-attach volume can attach anywhere), 2) the PV's nodeAffinity (Local PV),
// 3) nowhere in particular. Tolerations come from the most recent workload pod that used the claim (GPU nodes
// are usually tainted).
// ponytail: VolumeAttachments are listed on demand, not watched.
func (c *Coordinator) place(ctx context.Context, pod *corev1.Pod, info PVCInfo, wl []*corev1.Pod) error {
	var newest *corev1.Pod
	for _, p := range wl {
		if newest == nil || p.CreationTimestamp.After(newest.CreationTimestamp.Time) {
			newest = p
		}
	}
	if newest != nil {
		pod.Spec.Tolerations = slices.Clone(newest.Spec.Tolerations)
	}
	if info.HostPath {
		return c.placeHostPath(ctx, pod, info, wl)
	}
	if singleNode(info) {
		vas, err := c.cs.StorageV1().VolumeAttachments().List(ctx, metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("list volume attachments: %w", err)
		}
		for _, va := range vas.Items {
			if va.Status.Attached && va.Spec.Source.PersistentVolumeName != nil && *va.Spec.Source.PersistentVolumeName == info.PVName {
				pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{
						{Key: "kubernetes.io/hostname", Operator: corev1.NodeSelectorOpIn, Values: []string{va.Spec.NodeName}}}}}}}}
				return nil
			}
		}
	}
	pv, err := c.cs.CoreV1().PersistentVolumes().Get(ctx, info.PVName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if na := pv.Spec.NodeAffinity; na != nil && na.Required != nil {
		pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: na.Required.DeepCopy()}}
	}
	return nil
}
