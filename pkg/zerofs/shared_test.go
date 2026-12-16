package zerofs

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

func TestSharedProvisioningAndCredentialRollout(t *testing.T) {
	ctx := t.Context()
	var initialized atomic.Bool
	s3Endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "GET" && req.URL.Query().Get("list-type") == "2" {
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`)
			return
		}
		if req.Method != "HEAD" || !strings.HasSuffix(req.URL.Path, "/zerofs.key") {
			t.Errorf("unexpected S3 request %s %s", req.Method, req.URL.Path)
		}
		switch {
		case !initialized.Load():
			w.WriteHeader(http.StatusNotFound)
		case strings.Contains(req.Header.Get("Authorization"), "Credential=new-key/"):
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer s3Endpoint.Close()

	client := fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "s3-credentials", Namespace: "default"},
		Data: map[string][]byte{
			DefaultAWSAccessKeyIDKey:     []byte("old-key"),
			DefaultAWSSecretAccessKeyKey: []byte("old-secret"),
		},
	})
	newManager := func() *Manager {
		manager := NewManager("default", "", "zerofs:2.3.7")
		manager.SetClient(client)
		manager.SetSharedS3(SharedS3{SecretName: "s3-credentials", Endpoint: s3Endpoint.URL, Region: "us-east-1", AllowHTTP: true})
		return manager
	}
	manager := newManager()
	secrets := client.CoreV1().Secrets("default")
	deployments := client.AppsV1().Deployments("default")
	server := func(volume string) *appsv1.Deployment {
		t.Helper()
		d, err := deployments.Get(ctx, manager.GetDeploymentName(volume), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	password := func(volume string) string {
		t.Helper()
		s, err := secrets.Get(ctx, manager.GetEncryptionSecretName(volume), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !ptr.Deref(s.Immutable, false) || len(s.Data) != 1 {
			t.Fatal("expected an immutable password-only Secret")
		}
		return string(s.Data[encryptionPasswordKey])
	}
	create := func(volume string, protocol Protocol) {
		t.Helper()
		_, podIP, err := manager.CreateZerofsDeployment(ctx, volume, "s3://bucket/volumes/"+volume, protocol, "", nil, nil, 1)
		if err != nil || podIP != "" {
			t.Fatalf("shared volume must use a stable Service: %v", err)
		}
	}
	create("nfs", ProtocolNFS)
	create("ninep", ProtocolNinep)
	first, second := password("nfs"), password("ninep")
	if len(first) != 64 || len(second) != 64 || first == second {
		t.Fatal("expected independent 256-bit generated passwords")
	}
	create("nfs", ProtocolNFS)
	if password("nfs") != first {
		t.Fatal("provisioning retry replaced an encryption password")
	}
	initialized.Store(true)

	config, err := client.CoreV1().ConfigMaps("default").Get(ctx, sharedConfigMap, metav1.GetOptions{})
	if err != nil || !ptr.Deref(config.Immutable, false) || config.Data["zerofs.toml"] != sharedConfigTOML {
		t.Fatalf("expected the immutable, shared template: %v", err)
	}
	for _, volume := range []string{"nfs", "ninep"} {
		d := server(volume)
		if d.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
			t.Fatal("expected a single server during rollouts")
		}
		for _, variable := range d.Spec.Template.Spec.Containers[0].Env {
			switch variable.Name {
			case "ZEROFS_PASSWORD":
				if variable.ValueFrom.SecretKeyRef.Name != manager.GetEncryptionSecretName(volume) {
					t.Fatal("expected per-volume password reference")
				}
			case "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY":
				if variable.ValueFrom.SecretKeyRef.Name != "s3-credentials" {
					t.Fatal("expected shared credentials reference")
				}
			}
		}
	}

	updateCredentials := func(key string) {
		t.Helper()
		s, err := secrets.Get(ctx, "s3-credentials", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		s.Labels = map[string]string{"unrelated": "change"}
		if key != "" {
			s.Data[DefaultAWSAccessKeyIDKey] = []byte(key)
			s.Data[DefaultAWSSecretAccessKeyKey] = []byte("replacement-secret")
		}
		if _, err := secrets.Update(ctx, s, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	reconcile := func() {
		t.Helper()
		if err := manager.reconcileSharedCredentials(ctx); err != nil {
			t.Fatal(err)
		}
	}
	updateCredentials("")
	reconcile()
	updateCredentials("invalid-key")
	if err := manager.reconcileSharedCredentials(ctx); err == nil {
		t.Fatal("expected invalid credentials to block rollout")
	}
	for _, volume := range []string{"nfs", "ninep"} {
		if *server(volume).Spec.Replicas != 1 {
			t.Fatal("server stopped on rejected credentials")
		}
	}

	updateCredentials("new-key")
	reconcile()
	active, queued := "nfs", "ninep"
	if *server(active).Spec.Replicas == 1 {
		active, queued = queued, active
	}
	if *server(active).Spec.Replicas != 0 || *server(queued).Spec.Replicas != 1 {
		t.Fatal("expected exactly one server to drain")
	}
	draining := server(active)
	terminating := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "old-pod", Namespace: "default", Labels: draining.Spec.Selector.MatchLabels,
	}}
	pods := client.CoreV1().Pods("default")
	if _, err := pods.Create(ctx, terminating, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	manager = newManager()
	reconcile()
	if *server(active).Spec.Replicas != 0 {
		t.Fatal("replacement started before the old Pod exited")
	}
	if err := pods.Delete(ctx, terminating.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	running := server(active)
	if *running.Spec.Replicas != 1 ||
		running.Spec.Template.Annotations[annotationCredentialRevision] == draining.Spec.Template.Annotations[annotationCredentialRevision] {
		t.Fatal("controller restart did not resume the cutover")
	}
	running.Status.UpdatedReplicas, running.Status.AvailableReplicas = 1, 1
	if _, err := deployments.UpdateStatus(ctx, running, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	reconcile()
	if *server(queued).Spec.Replicas != 0 || server(active).Annotations[annotationCredentialPending] != "" {
		t.Fatal("next volume did not drain after readiness of the first")
	}
	if password("nfs") != first || password("ninep") != second {
		t.Fatal("credential rotation changed volume encryption passwords")
	}

	manager.newS3ClientFn = func(S3ClientConfig) s3API {
		return &managerMockS3Client{listErr: fmt.Errorf("simulated cleanup failure")}
	}
	if err := manager.DeleteZerofsDeployment(ctx, active); err == nil {
		t.Fatal("expected S3 cleanup failure to reach the caller")
	}
	if server(active).Annotations[annotationDeleting] == "" || password(active) == "" {
		t.Fatal("failed deletion must keep a stopped server and its encryption Secret")
	}
	manager.newS3ClientFn = func(S3ClientConfig) s3API { return &managerMockS3Client{} }
	if err := manager.DeleteZerofsDeployment(ctx, active); err != nil {
		t.Fatal(err)
	}
	if _, err := secrets.Get(ctx, manager.GetEncryptionSecretName(active), metav1.GetOptions{}); !errors.IsNotFound(err) {
		t.Fatal("successful deletion must remove the encryption Secret")
	}
	// The S3 test server still reports an initialized key. Restoring a volume
	// without its encryption Secret must not generate an unrelated password.
	if _, _, err := manager.CreateZerofsDeployment(ctx, active, "s3://bucket/volumes/"+active, ProtocolNFS, "", nil, nil, 1); err == nil {
		t.Fatal("expected provisioning to reject an initialized volume with no password")
	}
	if _, err := secrets.Get(ctx, manager.GetEncryptionSecretName(active), metav1.GetOptions{}); !errors.IsNotFound(err) {
		t.Fatal("provisioning must not replace the missing password")
	}
}
