package zerofs

import (
	"maps"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

func TestNinepFailoverFollowsScheduledConsumer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		alter    func(*failoverFixture)
		wantMove bool
	}{
		{name: "9P follows pending replacement pod after source fence", wantMove: true},
		{name: "shared S3 configuration", wantMove: true, alter: func(f *failoverFixture) {
			f.deployment.Labels = maps.Clone(f.deployment.Labels)
			f.deployment.Labels[sharedConfigLabel] = sharedConfigMode
			f.deployment.Spec.Strategy.Type = appsv1.RecreateDeploymentStrategyType
		}},
		{name: "NotReady is not fencing", alter: func(f *failoverFixture) { f.source.Spec.Taints = nil }},
		{name: "source is still Ready", alter: func(f *failoverFixture) { f.source.Status.Conditions[0].Status = corev1.ConditionTrue }},
		{name: "source consumer is still present", alter: func(f *failoverFixture) { f.addConsumer("old", f.source.Name) }},
		{name: "no replacement node assigned", alter: func(f *failoverFixture) { f.consumer.Spec.NodeName = "" }},
		{name: "replacement nodes disagree", alter: func(f *failoverFixture) { f.addConsumer("other", "other-node") }},
		{name: "target not Ready", alter: func(f *failoverFixture) { f.target.Status.Conditions[0].Status = corev1.ConditionUnknown }},
		{name: "different CSI driver", alter: func(f *failoverFixture) { f.pv.Spec.CSI.Driver = "different.example.com" }},
		{name: "stale ClaimRef", alter: func(f *failoverFixture) { f.pv.Spec.ClaimRef.UID = "previous-claim" }},
		{name: "different volume handle", alter: func(f *failoverFixture) { f.pv.Spec.CSI.VolumeHandle = "another-volume" }},
		{name: "legacy PV lacks stable endpoint", alter: func(f *failoverFixture) { delete(f.pv.Spec.CSI.VolumeAttributes, "serverIP") }},
		{name: "NFS is unchanged", alter: func(f *failoverFixture) {
			f.deployment.Annotations[AnnotationProtocol] = string(ProtocolNFS)
			f.deployment.Labels[ProtocolLabel] = string(ProtocolNFS)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFailoverFixture()
			if tc.alter != nil {
				tc.alter(f)
			}
			client := f.client()
			f.manager.SetClient(client)
			ctx := t.Context()
			run := func() {
				t.Helper()
				if err := f.manager.reconcileNinepFailover(ctx, failoverTestDriver); err != nil {
					t.Fatal(err)
				}
			}
			check := func(node string, replicas int32) {
				t.Helper()
				d, err := client.AppsV1().Deployments(f.deployment.Namespace).Get(ctx, f.deployment.Name, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if got := ptr.Deref(d.Spec.Replicas, 1); got != replicas || d.Spec.Template.Spec.NodeName != node || d.Annotations[AnnotationNodeName] != node {
					t.Fatalf("server pin = %q/%q and replicas = %d, want %q and %d", d.Spec.Template.Spec.NodeName, d.Annotations[AnnotationNodeName], got, node, replicas)
				}
			}
			run()
			if !tc.wantMove {
				check(f.source.Name, 1)
				assertFailoverWrites(t, client, 0)
				return
			}
			check(f.source.Name, 0)
			assertFailoverWrites(t, client, 1)
			client.ClearActions()
			run()
			assertFailoverWrites(t, client, 0)
			// Simulate controller observation of scale-down, followed by separate Pod GC.
			ds := client.AppsV1().Deployments(f.deployment.Namespace)
			d, err := ds.Get(ctx, f.deployment.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			d.Status.ObservedGeneration = d.Generation
			if _, err := ds.UpdateStatus(ctx, d, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			client.ClearActions()
			run()
			assertFailoverWrites(t, client, 0)
			rs := client.AppsV1().ReplicaSets(f.deployment.Namespace)
			f.rs.Spec.Replicas = ptr.To(int32(0))
			f.rs.Status.ObservedGeneration = f.rs.Generation
			if _, err := rs.Update(ctx, f.rs, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			client.ClearActions()
			run()
			check(f.source.Name, 0)
			assertFailoverWrites(t, client, 0)
			if err := client.CoreV1().Pods(f.deployment.Namespace).Delete(ctx, f.server.Name, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}

			// Restarting the controller does not lose the drain state. Revoking the
			// fence before it finishes must keep it from starting the replacement.
			m := NewManager(f.deployment.Namespace, "", "")
			m.SetClient(client)
			f.manager = m
			nodes := client.CoreV1().Nodes()
			taints := f.source.Spec.Taints
			f.source.Spec.Taints = nil
			if _, err := nodes.Update(ctx, f.source, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			client.ClearActions()
			run()
			assertFailoverWrites(t, client, 0)
			f.source.Spec.Taints = taints
			if _, err := nodes.Update(ctx, f.source, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			client.ClearActions()
			run()
			check(f.target.Name, 1)
			run()
			assertFailoverWrites(t, client, 1)
		})
	}
}

const failoverTestDriver = "zerofs.csi.example.com"

type failoverFixture struct {
	manager          *Manager
	deployment       *appsv1.Deployment
	rs               *appsv1.ReplicaSet
	service          *corev1.Service
	server, consumer *corev1.Pod
	source, target   *corev1.Node
	pv               *corev1.PersistentVolume
	pvc              *corev1.PersistentVolumeClaim
	extra            *corev1.Pod
}

func newFailoverFixture() *failoverFixture {
	const volume, source, target = "volume-handle", "lost-node", "replacement-node"
	m := NewManager("zerofs-csi", "", "zerofs:2.3.7")
	d := m.buildDeployment(m.GetDeploymentName(volume), volume, m.GetSecretName(volume), ProtocolNinep, source, 1024)
	d.Annotations = m.buildVolumeAnnotations("s3://bucket/volume", ProtocolNinep, source, 1024, nil)
	d.Annotations[AnnotationVolumeID] = volume
	d.UID, d.Generation = "server-deployment", 2
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "existing-rs", Namespace: d.Namespace, UID: "old-rs", Labels: d.Spec.Template.Labels, Generation: 2,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("Deployment"))}}, Spec: appsv1.ReplicaSetSpec{Replicas: ptr.To(int32(1))}}
	server := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "old-server", Namespace: d.Namespace, Labels: d.Spec.Template.Labels}, Spec: corev1.PodSpec{NodeName: source}}
	svc := m.buildService(m.GetServiceName(volume), volume, ProtocolNinep)
	svc.Spec.ClusterIP = "10.96.0.10"
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "apps", UID: "claim-uid"}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "pv-name"}, Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}}
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: pvc.Spec.VolumeName}, Spec: corev1.PersistentVolumeSpec{
		ClaimRef:               &corev1.ObjectReference{Name: pvc.Name, Namespace: pvc.Namespace, UID: pvc.UID},
		PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: failoverTestDriver, VolumeHandle: volume, VolumeAttributes: map[string]string{"serverIP": svc.Spec.ClusterIP, "protocol": "ninep"}}},
	}, Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound}}
	oldNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: source, UID: "old-node-uid"}, Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: corev1.TaintNodeOutOfService, Effect: corev1.TaintEffectNoExecute}}}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}}}
	newNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: target, UID: "new-node-uid"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	consumer := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "new-client", Namespace: pvc.Namespace}, Spec: corev1.PodSpec{NodeName: target, Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name}}}}}, Status: corev1.PodStatus{Phase: corev1.PodPending}}
	return &failoverFixture{manager: m, deployment: d, rs: rs, service: svc, server: server, consumer: consumer, source: oldNode, target: newNode, pv: pv, pvc: pvc}
}

func (f *failoverFixture) addConsumer(name, node string) {
	f.extra = f.consumer.DeepCopy()
	f.extra.Name, f.extra.Spec.NodeName = name, node
}

func (f *failoverFixture) client() *fake.Clientset {
	client := fake.NewSimpleClientset(f.deployment, f.rs, f.service, f.server, f.consumer, f.source, f.target, f.pv, f.pvc)
	if f.extra != nil {
		_ = client.Tracker().Add(f.extra)
	}
	return client
}

func assertFailoverWrites(t *testing.T, client *fake.Clientset, want int) {
	t.Helper()
	updates := 0
	for _, action := range client.Actions() {
		if action.Matches("update", "deployments") {
			updates++
			continue
		}
		if action.GetVerb() != "get" && action.GetVerb() != "list" {
			t.Errorf("unexpected write: %s %s", action.GetVerb(), action.GetResource().Resource)
		}
	}
	if updates != want {
		t.Fatalf("got %d Deployment updates, want %d", updates, want)
	}
}
