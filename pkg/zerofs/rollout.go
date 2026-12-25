package zerofs

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	stdErrors "errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
)

const (
	annotationCredentialRevision = "zerofs.csi.sorend.github.com/s3-credential-revision"
	annotationCredentialReady    = "zerofs.csi.sorend.github.com/s3-credential-ready"
	annotationCredentialPending  = "zerofs.csi.sorend.github.com/s3-credential-rollout"
)

// The private signing key makes revisions stable across restarts and rollback
// without publishing a credential hash that can be used to guess the password.
func (m *Manager) sharedCredentialRevision(ctx context.Context) (string, S3ClientConfig, error) {
	var cfg S3ClientConfig
	secrets := m.k8sClient.CoreV1().Secrets(m.namespace)
	name := "zerofs-s3-rollout-" + hashVolumeID(m.sharedS3.SecretName)
	state, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		state, err = secrets.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: m.namespace,
				Labels: map[string]string{AppLabel: "csi-driver-zerofs"},
			},
			Immutable: ptr.To(true),
			Data:      map[string][]byte{"signingKey": []byte(randomPassword())},
		}, metav1.CreateOptions{})
		if errors.IsAlreadyExists(err) {
			state, err = secrets.Get(ctx, name, metav1.GetOptions{})
		}
	}
	if err != nil {
		return "", cfg, err
	}
	if !ptr.Deref(state.Immutable, false) || len(state.Data["signingKey"]) != 64 {
		return "", cfg, fmt.Errorf("invalid S3 rollout revision Secret %s", name)
	}
	access, secret, err := m.getAWSCredentialsFromSecret(ctx, m.sharedS3.SecretName, DefaultAWSAccessKeyIDKey, DefaultAWSSecretAccessKeyKey)
	if err != nil {
		return "", cfg, err
	}
	revision := hmac.New(sha256.New, state.Data["signingKey"])
	fmt.Fprintf(revision, "%q:%q", access, secret)
	return hex.EncodeToString(revision.Sum(nil)), S3ClientConfig{AccessKeyID: access, SecretAccessKey: secret}, nil
}

func (m *Manager) RunSharedRollouts(ctx context.Context) {
	lock := &resourcelock.LeaseLock{
		LeaseMeta: metav1.ObjectMeta{Name: "zerofs-s3-credential-rollout", Namespace: m.namespace},
		Client:    m.k8sClient.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{
			Identity: randomPassword(),
		},
	}
	for ctx.Err() == nil {
		leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
			Lock:          lock,
			LeaseDuration: 30 * time.Second,
			RenewDeadline: 20 * time.Second,
			RetryPeriod:   5 * time.Second,
			Callbacks: leaderelection.LeaderCallbacks{
				OnStartedLeading: m.watchSharedCredentials,
				OnStoppedLeading: func() {},
			},
		})
	}
}

func (m *Manager) watchSharedCredentials(ctx context.Context) {
	wake := make(chan struct{}, 1)
	trigger := func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	factory := informers.NewSharedInformerFactoryWithOptions(m.k8sClient, 0,
		informers.WithNamespace(m.namespace),
		informers.WithTweakListOptions(func(opts *metav1.ListOptions) {
			opts.FieldSelector = fields.OneTermEqualSelector("metadata.name", m.sharedS3.SecretName).String()
		}))
	informer := factory.Core().V1().Secrets().Informer()
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { trigger() },
		UpdateFunc: func(any, any) { trigger() },
		DeleteFunc: func(any) { trigger() },
	}); err != nil {
		klog.ErrorS(err, "Could not register shared S3 Secret watch")
	}
	factory.Start(ctx.Done())
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	trigger()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-ticker.C:
		}
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		if err := m.reconcileSharedCredentials(attempt); err != nil && ctx.Err() == nil {
			klog.ErrorS(err, "Shared S3 credential rollout is paused", "secret", m.sharedS3.SecretName)
		}
		cancel()
	}
}

func (m *Manager) reconcileSharedCredentials(ctx context.Context) error {
	revision, credentials, err := m.sharedCredentialRevision(ctx)
	if err != nil {
		return err
	}
	deployments := m.k8sClient.AppsV1().Deployments(m.namespace)
	list, err := deployments.List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{AppLabel: "zerofs-server", sharedConfigLabel: sharedConfigMode}.String(),
	})
	if err != nil {
		return err
	}
	var next *appsv1.Deployment
	for i := range list.Items {
		deployment := &list.Items[i]
		if deployment.Annotations[AnnotationAWSSecretName] != m.sharedS3.SecretName ||
			deployment.DeletionTimestamp != nil || deployment.Annotations[annotationDeleting] != "" ||
			deployment.Annotations[annotationRelocationTarget] != "" {
			continue
		}
		if deployment.Annotations[annotationCredentialPending] != "" {
			next = deployment
			break
		}
		if ptr.Deref(deployment.Spec.Replicas, 1) != 1 {
			continue
		}
		current := deployment.Spec.Template.Annotations[annotationCredentialRevision]
		if current != revision || (deploymentReady(deployment) && deployment.Annotations[annotationCredentialReady] != current) {
			if next == nil {
				next = deployment
			}
		}
	}
	if next == nil {
		return nil
	}
	if err := m.reconcileDeploymentCredentials(ctx, next, revision, credentials); err != nil {
		return fmt.Errorf("volume %s: %w", next.Annotations[AnnotationVolumeID], err)
	}
	return nil
}

func deploymentReady(deployment *appsv1.Deployment) bool {
	return deployment.Status.ObservedGeneration >= deployment.Generation &&
		deployment.Status.UpdatedReplicas == 1 && deployment.Status.AvailableReplicas == 1
}

func (m *Manager) reconcileDeploymentCredentials(ctx context.Context, d *appsv1.Deployment, revision string, cfg S3ClientConfig) error {
	current := d.Spec.Template.Annotations[annotationCredentialRevision]
	pending := d.Annotations[annotationCredentialPending] != ""
	volumeID := d.Annotations[AnnotationVolumeID]
	switch {
	case ptr.Deref(d.Spec.Replicas, 1) == 0:
		if !pending {
			return nil
		}
		stopped, err := m.sharedServerStopped(ctx, d)
		if err != nil || !stopped {
			return err
		}
		if d.Annotations[annotationCredentialPending] != revision {
			if err := m.checkSharedCredentials(ctx, d, cfg); err != nil {
				return err
			}
		}
		d.Spec.Replicas = ptr.To(int32(1))
		if d.Spec.Template.Annotations == nil {
			d.Spec.Template.Annotations = make(map[string]string)
		}
		d.Spec.Template.Annotations[annotationCredentialRevision] = revision
		d.Annotations[annotationCredentialPending] = revision
	case current == revision:
		if !deploymentReady(d) {
			if pending {
				return fmt.Errorf("replacement server is not ready")
			}
			return nil
		}
		d.Annotations[annotationCredentialReady] = revision
		delete(d.Annotations, annotationCredentialPending)
	default:
		if err := m.CheckVolumePassword(ctx, volumeID); err != nil {
			return err
		}
		if err := m.checkSharedCredentials(ctx, d, cfg); err != nil {
			return err
		}
		d.Spec.Replicas = ptr.To(int32(0))
		d.Annotations[annotationCredentialPending] = revision
	}
	// Use the resource version from the list to avoid overwriting a concurrent
	// deletion, scale, or configuration update.
	_, err := m.k8sClient.AppsV1().Deployments(m.namespace).Update(ctx, d, metav1.UpdateOptions{})
	return err
}

func (m *Manager) sharedServerStopped(ctx context.Context, d *appsv1.Deployment) (bool, error) {
	if d.Status.ObservedGeneration < d.Generation || d.Status.Replicas != 0 {
		return false, nil
	}
	pods, err := m.k8sClient.CoreV1().Pods(m.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set(d.Spec.Selector.MatchLabels).String(),
	})
	return err == nil && len(pods.Items) == 0, err
}

func (m *Manager) checkSharedCredentials(ctx context.Context, d *appsv1.Deployment, cfg S3ClientConfig) error {
	cfg.Endpoint = d.Annotations[AnnotationAWSEndpoint]
	cfg.Region = d.Annotations[annotationAWSRegion]
	cfg.AllowHTTP = d.Annotations[AnnotationAWSAllowHTTP] == "true"
	if err := headWrappedKey(ctx, d.Annotations[AnnotationStorageURL], cfg); err != nil {
		if wrappedKeyMissing(err) && d.Annotations[annotationCredentialReady] == "" && !deploymentReady(d) {
			return checkUninitializedPrefix(ctx, d.Annotations[AnnotationStorageURL], cfg)
		}
		return fmt.Errorf("new S3 credentials could not read the wrapped key: %w", err)
	}
	return nil
}

func wrappedKeyMissing(err error) bool {
	var apiErr smithy.APIError
	return stdErrors.As(err, &apiErr) && (apiErr.ErrorCode() == "NotFound" || apiErr.ErrorCode() == "NoSuchKey")
}

func checkUninitializedPrefix(ctx context.Context, storageURL string, cfg S3ClientConfig) error {
	loc, err := parseS3URL(storageURL)
	if err != nil {
		return err
	}
	prefix := strings.TrimSuffix(loc.Prefix, "/") + "/"
	objects, err := newS3Client(cfg).ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String(loc.Bucket), Prefix: aws.String(prefix), MaxKeys: aws.Int32(8),
	})
	if err != nil {
		return fmt.Errorf("check uninitialized volume prefix: %w", err)
	}
	if ptr.Deref(objects.IsTruncated, false) {
		return fmt.Errorf("volume prefix has objects but no verified wrapped key")
	}
	for _, object := range objects.Contents {
		name := strings.TrimPrefix(aws.ToString(object.Key), prefix)
		// ZeroFS can write its bucket ID and a compatibility probe before
		// initializing the wrapped data key.
		if name != ".zerofs_bucket_id" && !strings.HasPrefix(name, ".zerofs_compatibility_test_") {
			return fmt.Errorf("volume prefix has objects but no verified wrapped key")
		}
	}
	return nil
}

func headWrappedKey(ctx context.Context, storageURL string, cfg S3ClientConfig) error {
	loc, err := parseS3URL(storageURL)
	if err != nil {
		return err
	}
	key := strings.TrimSuffix(loc.Prefix, "/") + "/zerofs.key"
	_, err = newS3Client(cfg).HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(loc.Bucket), Key: aws.String(key)})
	return err
}
