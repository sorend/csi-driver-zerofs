package zerofs

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

const relocationMarker = "zerofs.csi.sorend.github.com/relocation-target"

func TestRelocateNinepVolume(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		protocol                    Protocol
		shared, fenced, failDelete  bool
		unready, foreign, wrongNode bool
	}{
		{name: "legacy", fenced: true},
		{name: "shared", shared: true, fenced: true},
		{name: "retry interrupted drain", fenced: true, failDelete: true},
		{name: "unconfirmed despite lost source"},
		{name: "wrong protocol", protocol: ProtocolNFS, fenced: true},
		{name: "unready destination", fenced: true, unready: true},
		{name: "matching pod belongs to another controller", fenced: true, foreign: true},
		{name: "owned pod is not on fenced node", fenced: true, wrongNode: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const volume, source, target, namespace = "pvc-relocate", "lost", "healthy", "csi"
			protocol := tc.protocol
			if protocol == "" {
				protocol = ProtocolNinep
			}
			m := NewManager(namespace, "", "zerofs:2.3.7")
			name := m.GetDeploymentName(volume)
			const storage = "s3://bucket/volumes/pvc-relocate"
			d := m.buildDeployment(name, volume, m.GetSecretName(volume), protocol, source, 1024)
			if tc.shared {
				d = m.buildSharedDeployment(volume, storage, protocol, source, 1024, nil, "revision")
			}
			d.Annotations = m.buildVolumeAnnotations(storage, protocol, source, 1024, nil)
			d.Annotations[AnnotationVolumeID] = volume
			d.UID, d.Generation, d.Status.ObservedGeneration = "deployment-uid", 1, 1
			rs := &appsv1.ReplicaSet{
				ObjectMeta: metav1.ObjectMeta{Name: "server-rs", Namespace: namespace, UID: "rs-uid", Labels: d.Spec.Template.Labels,
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("Deployment"))}},
				Spec: appsv1.ReplicaSetSpec{Replicas: ptr.To(int32(1)), Template: *d.Spec.Template.DeepCopy()},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "server-pod", Namespace: namespace, UID: "pod-uid", Labels: d.Spec.Template.Labels,
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}},
				Spec: corev1.PodSpec{NodeName: source},
			}
			if tc.foreign {
				pod.OwnerReferences[0].UID = "foreign-rs"
			}
			if tc.wrongNode {
				pod.Spec.NodeName = target
			}
			service := m.buildService(m.GetServiceName(volume), volume, protocol)
			service.UID, service.Spec.ClusterIP = "service-uid", "10.96.0.10"
			node := func(name string, status corev1.ConditionStatus) *corev1.Node {
				return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
				}}
			}
			targetStatus := corev1.ConditionTrue
			if tc.unready {
				targetStatus = corev1.ConditionFalse
			}
			client := fake.NewSimpleClientset(d, rs, pod, service, node(source, corev1.ConditionUnknown), node(target, targetStatus))
			m.SetClient(client)
			var steps []string
			client.PrependReactor("update", "deployments", func(action ktesting.Action) (bool, runtime.Object, error) {
				updated := action.(ktesting.UpdateAction).GetObject().(*appsv1.Deployment)
				if ptr.Deref(updated.Spec.Replicas, 1) == 0 {
					steps = append(steps, "scale down")
					if updated.Annotations[relocationMarker] != target || updated.Spec.Template.Spec.NodeName != source {
						t.Error("scale-down must record destination without repinning")
					}
					// Simulate controller observation of scale-down, leaving the old Pod stuck.
					rs.Spec.Replicas = ptr.To(int32(0))
					if err := client.Tracker().Update(appsv1.SchemeGroupVersion.WithResource("replicasets"), rs, namespace); err != nil {
						return true, nil, err
					}
				} else {
					steps = append(steps, "start on destination")
				}
				return false, nil, nil
			})
			failDelete := tc.failDelete
			client.PrependReactor("delete", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
				steps = append(steps, "force delete")
				deleteAction := action.(ktesting.DeleteAction)
				opts := deleteAction.GetDeleteOptions()
				if deleteAction.GetName() != pod.Name || ptr.Deref(opts.GracePeriodSeconds, -1) != 0 ||
					opts.Preconditions == nil || ptr.Deref(opts.Preconditions.UID, "") != pod.UID {
					t.Error("force-delete must be restricted to the fenced Pod's UID")
				}
				if failDelete {
					failDelete = false
					return true, nil, errors.New("simulated deletion failure")
				}
				return false, nil, nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			move := func() error { return m.RelocateNinepVolume(ctx, volume, source, target, tc.fenced) }
			err := move()
			if !tc.fenced || tc.protocol == ProtocolNFS || tc.unready {
				if err == nil || len(steps) != 0 {
					t.Fatalf("expected rejection before any writes; error = %v, steps = %v", err, steps)
				}
				return
			}
			if tc.foreign || tc.wrongNode {
				if err == nil || slices.Contains(steps, "force delete") || slices.Contains(steps, "start on destination") {
					t.Fatalf("unexpected delete or restart; error = %v, steps = %v", err, steps)
				}
				return
			}
			want := []string{"scale down", "force delete", "start on destination"}
			if tc.failDelete {
				if err == nil || !slices.Equal(steps, want[:2]) {
					t.Fatalf("expected interrupted drain; error = %v, steps = %v", err, steps)
				}
				if err := m.RelocateNinepVolume(ctx, volume, source, "another-target", true); err == nil || len(steps) != 2 {
					t.Fatalf("conflicting retry was not rejected: %v, steps = %v", err, steps)
				}
				err = move()
				want = slices.Insert(want, 2, "force delete")
			}
			if err != nil || !slices.Equal(steps, want) {
				t.Fatalf("relocation error = %v, steps = %v, want %v", err, steps, want)
			}
			if err := move(); err != nil || !slices.Equal(steps, want) {
				t.Fatalf("completed relocation not idempotent: %v, steps = %v", err, steps)
			}
			moved, err := client.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil || moved.UID != d.UID || ptr.Deref(moved.Spec.Replicas, 0) != 1 || moved.Spec.Template.Spec.NodeName != target ||
				moved.Annotations[AnnotationNodeName] != target || moved.Annotations[AnnotationStorageURL] != storage || moved.Annotations[relocationMarker] != "" {
				t.Fatalf("unexpected Deployment after relocation: %v, %+v", err, moved)
			}
			for _, action := range client.Actions() {
				if action.GetVerb() != "get" && action.GetVerb() != "list" &&
					!action.Matches("update", "deployments") && !action.Matches("delete", "pods") {
					t.Errorf("unexpected write: %s %s", action.GetVerb(), action.GetResource().Resource)
				}
			}
		})
	}
}
