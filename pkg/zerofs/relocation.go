package zerofs

import (
	"context"
	"fmt"
	"maps"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
)

const (
	annotationRelocationTarget = "zerofs.csi.sorend.github.com/relocation-target"
	relocationPollInterval     = 250 * time.Millisecond
)

// RelocateNinepVolume moves a 9P server after the operator has fenced its source.
// A successful return means the replacement was configured, not that it is ready.
func (m *Manager) RelocateNinepVolume(ctx context.Context, volumeID, sourceNode, targetNode string, sourceFenced bool) error {
	if !sourceFenced {
		return fmt.Errorf("refusing 9P relocation without explicit source fencing")
	}
	if volumeID == "" || sourceNode == "" || targetNode == "" {
		return fmt.Errorf("volume, source node, and target node are required")
	}
	if sourceNode == targetNode {
		return fmt.Errorf("source and target node must differ")
	}
	if m.k8sClient == nil {
		return fmt.Errorf("kubernetes client not initialized")
	}

	deployments := m.k8sClient.AppsV1().Deployments(m.namespace)
	name := m.GetDeploymentName(volumeID)
	d, err := deployments.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get deployment %s for volume %s: %w", name, volumeID, err)
	}
	uid := d.UID
	replicas, err := validateRelocationDeployment(d, volumeID, sourceNode, targetNode)
	if err != nil {
		return err
	}
	if err := m.validateRelocationService(ctx, d, volumeID); err != nil {
		return err
	}
	if replicas == 1 && d.Annotations[annotationRelocationTarget] == "" && d.Spec.Template.Spec.NodeName == targetNode {
		return nil
	}
	if err := m.requireRelocationTarget(ctx, targetNode); err != nil {
		return err
	}

	if replicas == 1 {
		d.Spec.Replicas = ptr.To(int32(0))
		d.Annotations[annotationRelocationTarget] = targetNode
		updated, err := deployments.Update(ctx, d, metav1.UpdateOptions{})
		if err != nil {
			return fmt.Errorf("scale deployment %s to zero and record relocation target: %w", name, err)
		}
		if updated.UID != uid {
			return fmt.Errorf("deployment %s UID changed during relocation", name)
		}
	}

	return m.drainAndRelocate(ctx, d, sourceNode, targetNode)
}

func validateRelocationDeployment(d *appsv1.Deployment, volumeID, sourceNode, targetNode string) (int32, error) {
	if d.Annotations[AnnotationVolumeID] != volumeID {
		return 0, fmt.Errorf("deployment %s volume ID %q does not match %q", d.Name, d.Annotations[AnnotationVolumeID], volumeID)
	}
	protocol, labelProtocol := d.Annotations[AnnotationProtocol], d.Labels[ProtocolLabel]
	if (protocol == "" && labelProtocol == "") ||
		(protocol != "" && protocol != string(ProtocolNinep)) ||
		(labelProtocol != "" && labelProtocol != string(ProtocolNinep)) {
		return 0, fmt.Errorf("deployment %s is not a ninep volume", d.Name)
	}
	if d.DeletionTimestamp != nil || d.Annotations[annotationDeleting] != "" {
		return 0, fmt.Errorf("deployment %s is being deleted", d.Name)
	}
	if d.Spec.Paused || d.Annotations[annotationCredentialPending] != "" {
		return 0, fmt.Errorf("deployment %s is paused or has a credential rollout in progress", d.Name)
	}
	annotatedNode, podNode := d.Annotations[AnnotationNodeName], d.Spec.Template.Spec.NodeName
	if annotatedNode == "" || annotatedNode != podNode {
		return 0, fmt.Errorf("deployment %s has inconsistent node pins %q and %q", d.Name, annotatedNode, podNode)
	}
	if d.Spec.Selector == nil || len(d.Spec.Selector.MatchLabels) == 0 || len(d.Spec.Selector.MatchExpressions) != 0 {
		return 0, fmt.Errorf("deployment %s does not have a supported selector", d.Name)
	}

	replicas := ptr.Deref(d.Spec.Replicas, 1)
	marker := d.Annotations[annotationRelocationTarget]
	switch {
	case replicas == 1 && marker == "":
		if annotatedNode != sourceNode && annotatedNode != targetNode {
			return 0, fmt.Errorf("deployment %s is pinned to %q, not source %q or target %q", d.Name, annotatedNode, sourceNode, targetNode)
		}
	case replicas == 1:
		return 0, fmt.Errorf("deployment %s has a relocation marker with an active replica", d.Name)
	case replicas == 0:
		if marker == "" {
			return 0, fmt.Errorf("deployment %s has zero replicas without a relocation marker", d.Name)
		}
		if marker != targetNode {
			return 0, fmt.Errorf("deployment %s has conflicting relocation target %q", d.Name, marker)
		}
		if annotatedNode != sourceNode {
			return 0, fmt.Errorf("deployment %s is pinned to %q during relocation from %q", d.Name, annotatedNode, sourceNode)
		}
	default:
		return 0, fmt.Errorf("deployment %s has unsupported replica count %d", d.Name, replicas)
	}
	return replicas, nil
}

func (m *Manager) validateRelocationService(ctx context.Context, d *appsv1.Deployment, volumeID string) error {
	svc, err := m.k8sClient.CoreV1().Services(m.namespace).Get(ctx, m.GetServiceName(volumeID), metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get stable Service for volume %s: %w", volumeID, err)
	}
	if svc.DeletionTimestamp != nil || svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == corev1.ClusterIPNone {
		return fmt.Errorf("service %s is not a live, non-headless Service", svc.Name)
	}
	if !maps.Equal(svc.Spec.Selector, d.Spec.Selector.MatchLabels) {
		return fmt.Errorf("service %s selector does not match deployment %s", svc.Name, d.Name)
	}
	return nil
}

func (m *Manager) requireRelocationTarget(ctx context.Context, targetNode string) error {
	node, err := m.k8sClient.CoreV1().Nodes().Get(ctx, targetNode, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get relocation target node %s: %w", targetNode, err)
	}
	if node.DeletionTimestamp != nil || node.Spec.Unschedulable {
		return fmt.Errorf("relocation target node %s is deleting or cordoned", targetNode)
	}
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			if condition.Status != corev1.ConditionTrue {
				return fmt.Errorf("relocation target node %s is not Ready", targetNode)
			}
			return nil
		}
	}
	return fmt.Errorf("relocation target node %s has no Ready condition", targetNode)
}

func (m *Manager) drainAndRelocate(ctx context.Context, original *appsv1.Deployment, sourceNode, targetNode string) error {
	name, uid := original.Name, original.UID
	deployments := m.k8sClient.AppsV1().Deployments(m.namespace)
	pods := m.k8sClient.CoreV1().Pods(m.namespace)
	err := wait.PollUntilContextCancel(ctx, relocationPollInterval, true, func(ctx context.Context) (bool, error) {
		d, err := deployments.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Errorf("get deployment %s while draining: %w", name, err)
		}
		if d.UID != uid {
			return false, fmt.Errorf("deployment %s UID changed during relocation", name)
		}
		replicas, err := validateRelocationDeployment(d, original.Annotations[AnnotationVolumeID], sourceNode, targetNode)
		if err != nil {
			return false, err
		}
		if replicas != 0 {
			// Another invocation may have completed the same relocation.
			if d.Spec.Template.Spec.NodeName == targetNode {
				return true, nil
			}
			return false, fmt.Errorf("deployment resumed on the source during relocation")
		}
		// Do not remove Pod objects while the controllers can still recreate them.
		if d.Status.ObservedGeneration < d.Generation {
			return false, nil
		}

		selector := labels.Set(d.Spec.Selector.MatchLabels).String()
		replicaSets, err := m.k8sClient.AppsV1().ReplicaSets(m.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			return false, fmt.Errorf("list ReplicaSets while draining %s: %w", name, err)
		}
		controlled := map[types.UID]struct{}{}
		for i := range replicaSets.Items {
			rs := &replicaSets.Items[i]
			owner := metav1.GetControllerOf(rs)
			if owner == nil || owner.Kind != "Deployment" || owner.UID != uid {
				continue
			}
			controlled[rs.UID] = struct{}{}
			if ptr.Deref(rs.Spec.Replicas, 1) != 0 || rs.Status.ObservedGeneration < rs.Generation {
				return false, nil
			}
		}

		podList, err := pods.List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			return false, fmt.Errorf("list Pods while draining %s: %w", name, err)
		}
		for i := range podList.Items {
			pod := &podList.Items[i]
			if pod.Spec.NodeName != sourceNode {
				return false, fmt.Errorf("refusing to delete pod %s on node %q, not fenced source %q", pod.Name, pod.Spec.NodeName, sourceNode)
			}
			owner := metav1.GetControllerOf(pod)
			if owner == nil || owner.Kind != "ReplicaSet" {
				return false, fmt.Errorf("refusing to delete pod %s without a controlling ReplicaSet", pod.Name)
			}
			if _, ok := controlled[owner.UID]; !ok {
				return false, fmt.Errorf("refusing to delete pod %s owned by ReplicaSet %s not controlled by the Deployment", pod.Name, owner.Name)
			}
		}
		if len(podList.Items) == 0 {
			if err := m.requireRelocationTarget(ctx, targetNode); err != nil {
				return false, err
			}
			d.Annotations[AnnotationNodeName] = targetNode
			delete(d.Annotations, annotationRelocationTarget)
			d.Spec.Template.Spec.NodeName = targetNode
			d.Spec.Replicas = ptr.To(int32(1))
			// Use the resource version read before checking the drain state.
			_, err := deployments.Update(ctx, d, metav1.UpdateOptions{})
			if apierrors.IsConflict(err) {
				return false, nil
			}
			return err == nil, err
		}
		zero := int64(0)
		for i := range podList.Items {
			pod := &podList.Items[i]
			options := metav1.DeleteOptions{
				GracePeriodSeconds: &zero,
				Preconditions:      &metav1.Preconditions{UID: &pod.UID},
			}
			if pod.ResourceVersion != "" {
				rv := pod.ResourceVersion
				options.Preconditions.ResourceVersion = &rv
			}
			if err := pods.Delete(ctx, pod.Name, options); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
				return false, fmt.Errorf("force delete pod %s: %w", pod.Name, err)
			}
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("drain and repin Deployment %s (retry with the same nodes after checking fencing): %w", name, err)
	}
	return nil
}
