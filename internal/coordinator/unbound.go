package coordinator

import corev1 "k8s.io/api/core/v1"

// Unbound reports whether the PVC has no volume yet: status.phase != Bound or an empty spec.volumeName.
// Such a PVC is listed but cannot be served; in particular no temporary agent is created for it, because on a
// WaitForFirstConsumer storage class (local-path) the agent's own claim would be what binds the volume.
func Unbound(pvc *corev1.PersistentVolumeClaim) bool {
	return pvc.Status.Phase != corev1.ClaimBound || pvc.Spec.VolumeName == ""
}
