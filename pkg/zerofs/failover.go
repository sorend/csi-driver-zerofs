package zerofs

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
)

// A scale-to-zero owned by this controller can be resumed after a restart. The
// source UID prevents a Node recreated under the same name from authorizing it.
const annotationFailoverSourceUID = "zerofs.csi.sorend.github.com/failover-source-uid"

// RunNinepFailover follows a scheduled consumer after Kubernetes is explicitly
// told that its previous server node is out of service.
func (m *Manager) RunNinepFailover(ctx context.Context, driverName string) {
	wait.UntilWithContext(ctx, func(ctx context.Context) {
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := m.reconcileNinepFailover(attempt, driverName); err != nil && ctx.Err() == nil {
			klog.ErrorS(err, "9P failover reconciliation failed")
		}
	}, 5*time.Second)
}

func (m *Manager) reconcileNinepFailover(ctx context.Context, driverName string) error {
	nodes, err := m.k8sClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	fenced := make(map[string]*corev1.Node)
	for i := range nodes.Items {
		n := &nodes.Items[i]
		if failoverSourceFenced(n) {
			fenced[n.Name] = n
		}
	}
	if len(fenced) == 0 {
		return nil
	}

	deployments, err := m.k8sClient.AppsV1().Deployments(m.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{AppLabel: "zerofs-server", ComponentLabel: "server", ProtocolLabel: string(ProtocolNinep)}.String(),
	})
	if err != nil {
		return err
	}
	candidates := make(map[string]*appsv1.Deployment)
	for i := range deployments.Items {
		d := &deployments.Items[i]
		volumeID := d.Annotations[AnnotationVolumeID]
		source := fenced[d.Spec.Template.Spec.NodeName]
		if source != nil && volumeID != "" && d.Name == m.GetDeploymentName(volumeID) && canFailOver(d, source) {
			candidates[volumeID] = d
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	pvs, err := m.k8sClient.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	byVolume := make(map[string][]*corev1.PersistentVolume)
	for i := range pvs.Items {
		pv := &pvs.Items[i]
		if csi := pv.Spec.CSI; csi != nil && csi.Driver == driverName && candidates[csi.VolumeHandle] != nil {
			byVolume[csi.VolumeHandle] = append(byVolume[csi.VolumeHandle], pv)
		}
	}
	var errs []error
	// Use the Deployment list order, not map iteration, for reconciliation.
	for i := range deployments.Items {
		d := &deployments.Items[i]
		volumeID := d.Annotations[AnnotationVolumeID]
		if candidates[volumeID] != d || len(byVolume[volumeID]) != 1 {
			continue
		}
		if err := m.followNinepConsumer(ctx, d, byVolume[volumeID][0], fenced[d.Spec.Template.Spec.NodeName]); err != nil {
			errs = append(errs, fmt.Errorf("volume %s: %w", volumeID, err))
		}
	}
	return errors.Join(errs...)
}

func failoverSourceFenced(node *corev1.Node) bool {
	if node.UID == "" || !hasOutOfServiceTaint(node) {
		return false
	}
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionFalse || condition.Status == corev1.ConditionUnknown
		}
	}
	return false
}

func hasOutOfServiceTaint(node *corev1.Node) bool {
	for _, taint := range node.Spec.Taints {
		if taint.Key == corev1.TaintNodeOutOfService && (taint.Effect == corev1.TaintEffectNoExecute || taint.Effect == corev1.TaintEffectNoSchedule) {
			return true
		}
	}
	return false
}

func canFailOver(d *appsv1.Deployment, source *corev1.Node) bool {
	if d.UID == "" || d.DeletionTimestamp != nil || d.Spec.Paused || d.Annotations[annotationDeleting] != "" ||
		d.Annotations[annotationCredentialPending] != "" || d.Annotations[AnnotationNodeName] != source.Name ||
		d.Annotations[AnnotationProtocol] != string(ProtocolNinep) || d.Spec.Selector == nil ||
		len(d.Spec.Selector.MatchLabels) == 0 || len(d.Spec.Selector.MatchExpressions) != 0 {
		return false
	}
	marker := d.Annotations[annotationFailoverSourceUID]
	switch ptr.Deref(d.Spec.Replicas, 1) {
	case 1:
		return marker == ""
	case 0:
		return marker == string(source.UID)
	default:
		return false
	}
}

func (m *Manager) followNinepConsumer(ctx context.Context, d *appsv1.Deployment, pv *corev1.PersistentVolume, source *corev1.Node) error {
	ref := pv.Spec.ClaimRef
	if pv.DeletionTimestamp != nil || pv.Status.Phase != corev1.VolumeBound || ref == nil || ref.UID == "" ||
		ref.Namespace == "" || ref.Name == "" || pv.Spec.CSI.VolumeAttributes["protocol"] != string(ProtocolNinep) {
		return nil
	}
	pvc, err := m.k8sClient.CoreV1().PersistentVolumeClaims(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if pvc.UID != ref.UID || pvc.DeletionTimestamp != nil || pvc.Spec.VolumeName != pv.Name || pvc.Status.Phase != corev1.ClaimBound {
		return nil
	}
	name := m.GetServiceName(pv.Spec.CSI.VolumeHandle)
	svc, err := m.k8sClient.CoreV1().Services(m.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !stableNinepEndpoint(pv, svc, d) {
		return nil
	}
	if d.Annotations[annotationFailoverSourceUID] != "" {
		drained, err := m.ninepServerDrained(ctx, d)
		if err != nil || !drained {
			return err
		}
	}
	workloads, err := m.k8sClient.CoreV1().Pods(ref.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	target := ninepConsumerNode(workloads.Items, ref.Name, source.Name)
	if target == "" {
		return nil
	}
	nodes := m.k8sClient.CoreV1().Nodes()
	destination, err := nodes.Get(ctx, target, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !ninepDestinationReady(destination, d.Spec.Template.Spec.Tolerations) {
		return nil
	}
	// Recheck the fence just before each write rather than trusting the scan.
	liveSource, err := nodes.Get(ctx, source.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if liveSource.UID != source.UID || !failoverSourceFenced(liveSource) {
		return nil
	}
	moving := d.Annotations[annotationFailoverSourceUID] != ""
	if !moving {
		d.Spec.Replicas = ptr.To(int32(0))
		d.Annotations[annotationFailoverSourceUID] = string(source.UID)
	} else {
		// Use the current consumer placement, not a node saved at scale-down.
		d.Spec.Replicas = ptr.To(int32(1))
		d.Annotations[AnnotationNodeName] = target
		d.Spec.Template.Spec.NodeName = target
		delete(d.Annotations, annotationFailoverSourceUID)
	}
	// Full Update uses resourceVersion to exclude another relocation, credential
	// rollout, or deletion transition started since this Deployment was read.
	_, err = m.k8sClient.AppsV1().Deployments(m.namespace).Update(ctx, d, metav1.UpdateOptions{})
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		return nil // Reevaluate the current state on the next pass.
	}
	if err == nil {
		if moving {
			klog.InfoS("Moved 9P server to the consumer node", "deployment", d.Name, "source", source.Name, "target", target)
		} else {
			klog.InfoS("Draining 9P server on out-of-service node", "deployment", d.Name, "source", source.Name)
		}
	}
	return err
}

func stableNinepEndpoint(pv *corev1.PersistentVolume, svc *corev1.Service, d *appsv1.Deployment) bool {
	if svc.DeletionTimestamp != nil || svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == corev1.ClusterIPNone ||
		!maps.Equal(svc.Spec.Selector, d.Spec.Selector.MatchLabels) {
		return false
	}
	attrs := pv.Spec.CSI.VolumeAttributes
	if ip := attrs["serverIP"]; ip != "" {
		return ip == svc.Spec.ClusterIP
	}
	return attrs["server"] == svc.Name+"."+svc.Namespace+".svc.cluster.local"
}

func (m *Manager) ninepServerDrained(ctx context.Context, d *appsv1.Deployment) (bool, error) {
	if d.Status.ObservedGeneration < d.Generation {
		return false, nil
	}
	selector := metav1.ListOptions{LabelSelector: labels.Set(d.Spec.Selector.MatchLabels).String()}
	sets, err := m.k8sClient.AppsV1().ReplicaSets(m.namespace).List(ctx, selector)
	if err != nil {
		return false, err
	}
	for i := range sets.Items {
		rs := &sets.Items[i]
		// Even an orphaned ReplicaSet with the same Service labels must not
		// be able to start another server.
		if ptr.Deref(rs.Spec.Replicas, 1) != 0 || rs.Status.ObservedGeneration < rs.Generation {
			return false, nil
		}
	}
	// Kubernetes garbage-collects terminating Pods on the out-of-service node.
	// Do not force-delete them ourselves or start while any server Pod remains.
	pods, err := m.k8sClient.CoreV1().Pods(m.namespace).List(ctx, selector)
	return err == nil && len(pods.Items) == 0, err
}

func ninepConsumerNode(pods []corev1.Pod, claim, source string) string {
	target := ""
	for i := range pods {
		pod := &pods[i]
		node := pod.Spec.NodeName
		if node == "" || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		for _, vol := range pod.Spec.Volumes {
			if vol.PersistentVolumeClaim == nil || vol.PersistentVolumeClaim.ClaimName != claim {
				continue
			}
			if pod.DeletionTimestamp != nil || node == source || (target != "" && node != target) {
				return "" // Wait for the old consumer to disappear and placement to agree.
			}
			target = node
		}
	}
	return target
}

func ninepDestinationReady(node *corev1.Node, tolerations []corev1.Toleration) bool {
	if node.DeletionTimestamp != nil || node.Spec.Unschedulable || hasOutOfServiceTaint(node) {
		return false
	}
	for _, taint := range node.Spec.Taints {
		if taint.Effect != corev1.TaintEffectNoExecute && taint.Effect != corev1.TaintEffectNoSchedule {
			continue
		}
		tolerated := false
		for _, tol := range tolerations {
			if tol.ToleratesTaint(klog.Background(), &taint, false) && (taint.Effect != corev1.TaintEffectNoExecute || tol.TolerationSeconds == nil) {
				tolerated = true
				break
			}
		}
		if !tolerated {
			return false
		}
	}
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}
