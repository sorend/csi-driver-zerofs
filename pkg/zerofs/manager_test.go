package zerofs

import (
	"context"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	toml "github.com/pelletier/go-toml/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
)

func TestZerofs(t *testing.T) {
	gomega.RegisterFailHandler(ginkgo.Fail)
	ginkgo.RunSpecs(t, "Zerofs Suite")
}

var _ = ginkgo.Describe("Manager", func() {
	var (
		manager *Manager
	)

	ginkgo.BeforeEach(func() {
		manager = NewManager("default", "/var/lib/zerofs-csi", "ghcr.io/barre/zerofs:2.3.7")
	})

	ginkgo.Context("NewManager", func() {
		ginkgo.It("should create a manager with correct settings", func() {
			gomega.Expect(manager.namespace).To(gomega.Equal("default"))
			gomega.Expect(manager.workDir).To(gomega.Equal("/var/lib/zerofs-csi"))
			gomega.Expect(manager.zerofsImage).To(gomega.Equal("ghcr.io/barre/zerofs:2.3.7"))
		})
	})

	ginkgo.Context("GetServiceName", func() {
		ginkgo.It("should generate correct service name", func() {
			name := manager.GetServiceName("pvc-12345")
			gomega.Expect(name).To(gomega.Equal("zerofs-pvc-12345"))
		})
	})

	ginkgo.Context("GetDeploymentName", func() {
		ginkgo.It("should generate correct deployment name", func() {
			name := manager.GetDeploymentName("pvc-12345")
			gomega.Expect(name).To(gomega.Equal("zerofs-pvc-12345"))
		})
	})

	ginkgo.Context("GetSecretName", func() {
		ginkgo.It("should generate correct secret name", func() {
			name := manager.GetSecretName("pvc-12345")
			gomega.Expect(name).To(gomega.Equal("zerofs-config-pvc-12345"))
		})
	})

	ginkgo.Context("generateConfig", func() {
		ginkgo.DescribeTable("should enable the native Prometheus endpoint",
			func(protocol Protocol) {
				config, err := manager.generateConfig("s3://my-bucket/data", protocol, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(config).To(gomega.ContainSubstring(fmt.Sprintf("[prometheus]\naddresses = [\"0.0.0.0:%d\"]\n", MetricsPort)))
			},
			ginkgo.Entry("NFS", ProtocolNFS),
			ginkgo.Entry("9P", ProtocolNinep),
		)

		ginkgo.It("should generate valid config with defaults for NFS", func() {
			config, err := manager.generateConfig("s3://my-bucket/data", ProtocolNFS, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(config).To(gomega.ContainSubstring(`dir = "/tmp/zerofs-cache"`))
			gomega.Expect(config).To(gomega.ContainSubstring("s3://my-bucket/data"))
			gomega.Expect(config).To(gomega.ContainSubstring("0.0.0.0:2049"))
		})

		ginkgo.It("should generate valid config for 9P protocol", func() {
			config, err := manager.generateConfig("s3://my-bucket/data", ProtocolNinep, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(config).To(gomega.ContainSubstring("s3://my-bucket/data"))
			gomega.Expect(config).To(gomega.ContainSubstring("0.0.0.0:5564"))
		})

		ginkgo.It("should include encryption password from secrets", func() {
			secrets := map[string]string{
				"encryptionPassword": "my-secret-password",
			}
			config, err := manager.generateConfig("s3://my-bucket/data", ProtocolNFS, nil, secrets)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(config).To(gomega.ContainSubstring("my-secret-password"))
		})

		ginkgo.It("should use custom cache settings from params", func() {
			params := map[string]string{
				"cacheDir":    "/custom/cache",
				"cacheSizeGB": "20",
			}
			config, err := manager.generateConfig("s3://my-bucket/data", ProtocolNFS, params, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(config).To(gomega.ContainSubstring("/custom/cache"))
			gomega.Expect(config).To(gomega.ContainSubstring("disk_size_gb = 20"))
		})

		ginkgo.It("should not include credentials when awsSecretName is not provided", func() {
			params := map[string]string{
				"awsEndpoint": "http://minio:9000",
			}
			config, err := manager.generateConfig("s3://my-bucket/data", ProtocolNFS, params, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(config).NotTo(gomega.ContainSubstring("access_key_id"))
			gomega.Expect(config).NotTo(gomega.ContainSubstring("secret_access_key"))
			gomega.Expect(config).NotTo(gomega.ContainSubstring("http://minio:9000"))
		})

		ginkgo.It("should fetch AWS credentials from secret when awsSecretName is specified", func() {
			fakeClient := fake.NewSimpleClientset()
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "aws-credentials",
					Namespace: "default",
				},
				Data: map[string][]byte{
					"awsAccessKeyID":     []byte("secret-access-key"),
					"awsSecretAccessKey": []byte("secret-secret-key"),
				},
			}
			_, err := fakeClient.CoreV1().Secrets("default").Create(context.Background(), secret, metav1.CreateOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			manager.SetClient(fakeClient)
			params := map[string]string{
				"awsSecretName": "aws-credentials",
			}
			config, err := manager.generateConfigWithContext(context.Background(), "s3://my-bucket/data", ProtocolNFS, params, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(config).To(gomega.ContainSubstring("secret-access-key"))
			gomega.Expect(config).To(gomega.ContainSubstring("secret-secret-key"))
		})

		ginkgo.It("should return an error when secret fetch fails", func() {
			fakeClient := fake.NewSimpleClientset()
			manager.SetClient(fakeClient)

			params := map[string]string{
				"awsSecretName": "non-existent-secret",
			}
			_, err := manager.generateConfigWithContext(context.Background(), "s3://my-bucket/data", ProtocolNFS, params, nil)
			gomega.Expect(err).To(gomega.HaveOccurred())
			gomega.Expect(err.Error()).To(gomega.ContainSubstring("non-existent-secret"))
		})

		ginkgo.It("should include effective AWS annotations", func() {
			params := map[string]string{
				"awsEndpoint":           "http://minio:9000",
				"awsAllowHTTP":          "false",
				"awsSecretName":         "aws-credentials",
				"awsAccessKeyIDKey":     "my_key",
				"awsSecretAccessKeyKey": "my_secret",
			}
			annotations := manager.buildVolumeAnnotations("s3://my-bucket/data", ProtocolNFS, "", 1024, params)
			gomega.Expect(annotations[AnnotationAWSEndpoint]).To(gomega.Equal("http://minio:9000"))
			gomega.Expect(annotations[AnnotationAWSAllowHTTP]).To(gomega.Equal("false"))
			gomega.Expect(annotations[AnnotationAWSSecretName]).To(gomega.Equal("aws-credentials"))
			gomega.Expect(annotations[AnnotationAWSAccessKeyIDKey]).To(gomega.Equal("my_key"))
			gomega.Expect(annotations[AnnotationAWSSecretAccessKeyKey]).To(gomega.Equal("my_secret"))
		})

		ginkgo.It("should default awsAllowHTTP annotation when missing", func() {
			annotations := manager.buildVolumeAnnotations("s3://my-bucket/data", ProtocolNFS, "", 1024, map[string]string{})
			gomega.Expect(annotations[AnnotationAWSAllowHTTP]).To(gomega.Equal("true"))
			gomega.Expect(annotations[AnnotationAWSAccessKeyIDKey]).To(gomega.Equal(DefaultAWSAccessKeyIDKey))
			gomega.Expect(annotations[AnnotationAWSSecretAccessKeyKey]).To(gomega.Equal(DefaultAWSSecretAccessKeyKey))
		})

		ginkgo.It("should use custom key names from params to look up credentials in the secret", func() {
			fakeClient := fake.NewSimpleClientset()
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "aws-credentials",
					Namespace: "default",
				},
				Data: map[string][]byte{
					"my_access_key": []byte("custom-access-key"),
					"my_secret_key": []byte("custom-secret-key"),
				},
			}
			_, err := fakeClient.CoreV1().Secrets("default").Create(context.Background(), secret, metav1.CreateOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			manager.SetClient(fakeClient)
			params := map[string]string{
				"awsSecretName":         "aws-credentials",
				"awsAccessKeyIDKey":     "my_access_key",
				"awsSecretAccessKeyKey": "my_secret_key",
			}
			config, err := manager.generateConfigWithContext(context.Background(), "s3://my-bucket/data", ProtocolNFS, params, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(config).To(gomega.ContainSubstring("custom-access-key"))
			gomega.Expect(config).To(gomega.ContainSubstring("custom-secret-key"))
		})

		ginkgo.It("should use default key names when awsAccessKeyIDKey and awsSecretAccessKeyKey are not specified", func() {
			fakeClient := fake.NewSimpleClientset()
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "aws-credentials",
					Namespace: "default",
				},
				Data: map[string][]byte{
					"awsAccessKeyID":     []byte("default-access-key"),
					"awsSecretAccessKey": []byte("default-secret-key"),
				},
			}
			_, err := fakeClient.CoreV1().Secrets("default").Create(context.Background(), secret, metav1.CreateOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			manager.SetClient(fakeClient)
			params := map[string]string{
				"awsSecretName": "aws-credentials",
			}
			config, err := manager.generateConfigWithContext(context.Background(), "s3://my-bucket/data", ProtocolNFS, params, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(config).To(gomega.ContainSubstring("default-access-key"))
			gomega.Expect(config).To(gomega.ContainSubstring("default-secret-key"))
		})
	})

	ginkgo.Context("overrides", func() {
		credsParams := func(extra map[string]string) map[string]string {
			params := map[string]string{"awsSecretName": "aws-credentials"}
			for k, v := range extra {
				params[k] = v
			}
			return params
		}

		ginkgo.BeforeEach(func() {
			manager.SetClient(fake.NewSimpleClientset(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "aws-credentials", Namespace: "default"},
				Data: map[string][]byte{
					"awsAccessKeyID":     []byte("ak"),
					"awsSecretAccessKey": []byte("sk"),
				},
			}))
		})

		ginkgo.It("should overlay new keys and tables onto the generated config", func() {
			params := credsParams(map[string]string{
				"zerofs.aws.disable_bulk_delete":        "true",
				"zerofs.lsm.max_concurrent_compactions": "4",
				"zerofs.cache.ratio":                    "0.5",
			})
			config, err := manager.generateConfigWithContext(context.Background(), "s3://my-bucket/data", ProtocolNFS, params, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			var doc map[string]map[string]any
			gomega.Expect(toml.Unmarshal([]byte(config), &doc)).To(gomega.Succeed())
			gomega.Expect(doc["aws"]).To(gomega.HaveKeyWithValue("disable_bulk_delete", "true"))
			gomega.Expect(doc["aws"]).To(gomega.HaveKeyWithValue("access_key_id", "ak"))
			gomega.Expect(doc["lsm"]).To(gomega.HaveKeyWithValue("max_concurrent_compactions", int64(4)))
			gomega.Expect(doc["cache"]).To(gomega.HaveKeyWithValue("ratio", 0.5))
			gomega.Expect(doc["servers"]).To(gomega.HaveKey("nfs"))
		})

		ginkgo.It("should replace base keys and keep their string type", func() {
			params := credsParams(map[string]string{
				"zerofs.aws.allow_http":     "false",
				"zerofs.cache.dir":          "/other",
				"zerofs.cache.disk_size_gb": "7",
			})
			config, err := manager.generateConfigWithContext(context.Background(), "s3://my-bucket/data", ProtocolNFS, params, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			var doc map[string]map[string]any
			gomega.Expect(toml.Unmarshal([]byte(config), &doc)).To(gomega.Succeed())
			gomega.Expect(doc["aws"]).To(gomega.HaveKeyWithValue("allow_http", "false"))
			gomega.Expect(doc["cache"]).To(gomega.HaveKeyWithValue("dir", "/other"))
			gomega.Expect(doc["cache"]).To(gomega.HaveKeyWithValue("disk_size_gb", int64(7)))
		})

		ginkgo.It("should leave the config untouched without overlays", func() {
			params := credsParams(map[string]string{"env.RUST_LOG": "warn", "csi.storage.k8s.io/pvc/name": "x"})
			config, err := manager.generateConfigWithContext(context.Background(), "s3://my-bucket/data", ProtocolNFS, params, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(config).To(gomega.HavePrefix("[cache]\n"))
			gomega.Expect(config).NotTo(gomega.ContainSubstring("RUST_LOG"))
		})

		ginkgo.It("should reject a path through a non-table value", func() {
			params := credsParams(map[string]string{"zerofs.cache.dir.sub": "x"})
			_, err := manager.generateConfigWithContext(context.Background(), "s3://my-bucket/data", ProtocolNFS, params, nil)
			gomega.Expect(err).To(gomega.HaveOccurred())
		})

		ginkgo.DescribeTable("ValidateOverrides",
			func(params map[string]string, valid bool) {
				err := ValidateOverrides(params)
				if valid {
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
				} else {
					gomega.Expect(err).To(gomega.HaveOccurred())
				}
			},
			ginkgo.Entry("valid", map[string]string{"zerofs.aws.x_y-z": "1", "env.RUST_LOG": "warn"}, true),
			ginkgo.Entry("empty toml path", map[string]string{"zerofs.": "1"}, false),
			ginkgo.Entry("empty toml segment", map[string]string{"zerofs.aws..x": "1"}, false),
			ginkgo.Entry("bad env name", map[string]string{"env.1BAD": "1"}, false),
			ginkgo.Entry("empty env name", map[string]string{"env.": "1"}, false),
		)

		ginkgo.It("should set env vars sorted on the zerofs container", func() {
			fakeClient := fake.NewSimpleClientset()
			manager.SetClient(fakeClient)
			_, _, err := manager.CreateZerofsDeployment(
				context.Background(), "pvc-env-1", "s3://bucket/volumes/pvc-env-1",
				ProtocolNFS, "", map[string]string{"env.RUST_LOG": "warn", "env.A_VAR": "1"}, map[string]string{}, 1024)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			deployment, err := fakeClient.AppsV1().Deployments("default").Get(
				context.Background(), manager.GetDeploymentName("pvc-env-1"), metav1.GetOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(deployment.Spec.Template.Spec.Containers[0].Env).To(gomega.Equal([]corev1.EnvVar{
				{Name: "A_VAR", Value: "1"},
				{Name: "RUST_LOG", Value: "warn"},
			}))
		})
	})

	ginkgo.Context("buildDeployment", func() {
		ginkgo.DescribeTable("should expose a named metrics port without changing protocol ports or probes",
			func(protocol Protocol, portName string, port int32) {
				deployment := manager.buildDeployment("zerofs-pvc-12345", "pvc-12345", "zerofs-config-pvc-12345", protocol, "", 0)
				container := deployment.Spec.Template.Spec.Containers[0]
				gomega.Expect(container.Ports).To(gomega.ConsistOf(
					corev1.ContainerPort{Name: portName, ContainerPort: port, Protocol: corev1.ProtocolTCP},
					corev1.ContainerPort{Name: "metrics", ContainerPort: MetricsPort, Protocol: corev1.ProtocolTCP},
				))
				gomega.Expect(container.ReadinessProbe.TCPSocket.Port).To(gomega.Equal(intstr.FromInt(int(port))))
				gomega.Expect(container.LivenessProbe.TCPSocket.Port).To(gomega.Equal(intstr.FromInt(int(port))))
			},
			ginkgo.Entry("NFS", ProtocolNFS, "nfs", int32(NFSPort)),
			ginkgo.Entry("9P", ProtocolNinep, "ninep", int32(NinepPort)),
		)

		ginkgo.It("should build a valid deployment for NFS", func() {
			deployment := manager.buildDeployment("zerofs-pvc-12345", "pvc-12345", "zerofs-config-pvc-12345", ProtocolNFS, "", 1024*1024*1024)

			gomega.Expect(deployment.Name).To(gomega.Equal("zerofs-pvc-12345"))
			gomega.Expect(deployment.Namespace).To(gomega.Equal("default"))
			gomega.Expect(*deployment.Spec.Replicas).To(gomega.Equal(int32(1)))
			gomega.Expect(deployment.Spec.Template.Spec.Containers).To(gomega.HaveLen(1))

			container := deployment.Spec.Template.Spec.Containers[0]
			gomega.Expect(container.Name).To(gomega.Equal("zerofs"))
			gomega.Expect(container.Image).To(gomega.Equal("ghcr.io/barre/zerofs:2.3.7"))
			gomega.Expect(container.Ports).To(gomega.HaveLen(2))
		})

		ginkgo.It("should build a valid deployment for 9P", func() {
			deployment := manager.buildDeployment("zerofs-pvc-12345", "pvc-12345", "zerofs-config-pvc-12345", ProtocolNinep, "", 1024*1024*1024)

			container := deployment.Spec.Template.Spec.Containers[0]
			gomega.Expect(container.Ports[0].Name).To(gomega.Equal("ninep"))
			gomega.Expect(container.Ports[0].ContainerPort).To(gomega.Equal(int32(NinepPort)))
		})

		ginkgo.It("should set nodeName for 9P protocol", func() {
			deployment := manager.buildDeployment("zerofs-pvc-12345", "pvc-12345", "zerofs-config-pvc-12345", ProtocolNinep, "node-1", 1024*1024*1024)
			gomega.Expect(deployment.Spec.Template.Spec.NodeName).To(gomega.Equal("node-1"))
		})

		ginkgo.It("should set correct labels on deployment", func() {
			deployment := manager.buildDeployment("zerofs-pvc-12345", "pvc-12345", "zerofs-config-pvc-12345", ProtocolNFS, "", 0)

			labels := deployment.Labels
			gomega.Expect(labels[AppLabel]).To(gomega.Equal("zerofs-server"))
			gomega.Expect(labels[ComponentLabel]).To(gomega.Equal("server"))
			gomega.Expect(labels[VolumeLabel]).To(gomega.Equal("pvc-12345"))
			gomega.Expect(labels[ProtocolLabel]).To(gomega.Equal("nfs"))
		})

		ginkgo.It("should configure probes", func() {
			deployment := manager.buildDeployment("zerofs-pvc-12345", "pvc-12345", "zerofs-config-pvc-12345", ProtocolNFS, "", 0)

			container := deployment.Spec.Template.Spec.Containers[0]
			gomega.Expect(container.ReadinessProbe).NotTo(gomega.BeNil())
			gomega.Expect(container.LivenessProbe).NotTo(gomega.BeNil())
			gomega.Expect(container.ReadinessProbe.TCPSocket).NotTo(gomega.BeNil())
		})

		ginkgo.It("should mount config and data volumes", func() {
			deployment := manager.buildDeployment("zerofs-pvc-12345", "pvc-12345", "zerofs-config-pvc-12345", ProtocolNFS, "", 0)

			container := deployment.Spec.Template.Spec.Containers[0]
			gomega.Expect(container.VolumeMounts).To(gomega.HaveLen(2))

			volumeMounts := make(map[string]string)
			for _, vm := range container.VolumeMounts {
				volumeMounts[vm.Name] = vm.MountPath
			}
			gomega.Expect(volumeMounts[ConfigVolume]).To(gomega.Equal(ConfigPath))
			gomega.Expect(volumeMounts[DataVolume]).To(gomega.Equal(DataPath))
		})

		ginkgo.It("should use Secret volume source for config", func() {
			deployment := manager.buildDeployment("zerofs-pvc-12345", "pvc-12345", "zerofs-config-pvc-12345", ProtocolNFS, "", 0)

			var configVolume *corev1.Volume
			for _, v := range deployment.Spec.Template.Spec.Volumes {
				if v.Name == ConfigVolume {
					configVolume = &v
					break
				}
			}
			gomega.Expect(configVolume).NotTo(gomega.BeNil())
			gomega.Expect(configVolume.Secret).NotTo(gomega.BeNil())
			gomega.Expect(configVolume.Secret.SecretName).To(gomega.Equal("zerofs-config-pvc-12345"))
			gomega.Expect(configVolume.ConfigMap).To(gomega.BeNil())
		})
	})

	ginkgo.Context("buildService", func() {
		ginkgo.DescribeTable("should expose metrics through the internal service",
			func(protocol Protocol) {
				service := manager.buildService("zerofs-pvc-12345", "pvc-12345", protocol)
				gomega.Expect(service.Spec.Type).To(gomega.Equal(corev1.ServiceTypeClusterIP))
				gomega.Expect(service.Spec.Ports).To(gomega.ContainElement(corev1.ServicePort{
					Name:       "metrics",
					Port:       MetricsPort,
					TargetPort: intstr.FromString("metrics"),
					Protocol:   corev1.ProtocolTCP,
				}))
			},
			ginkgo.Entry("NFS", ProtocolNFS),
			ginkgo.Entry("9P", ProtocolNinep),
		)

		ginkgo.It("should build a valid service for NFS", func() {
			service := manager.buildService("zerofs-pvc-12345", "pvc-12345", ProtocolNFS)

			gomega.Expect(service.Name).To(gomega.Equal("zerofs-pvc-12345"))
			gomega.Expect(service.Namespace).To(gomega.Equal("default"))
			gomega.Expect(service.Spec.Type).To(gomega.Equal(corev1.ServiceTypeClusterIP))
			gomega.Expect(service.Spec.Ports).To(gomega.HaveLen(4))
		})

		ginkgo.It("should expose NFS and health ports", func() {
			service := manager.buildService("zerofs-pvc-12345", "pvc-12345", ProtocolNFS)

			ports := make(map[string]int32)
			for _, p := range service.Spec.Ports {
				ports[p.Name] = p.Port
			}
			gomega.Expect(ports["nfs"]).To(gomega.Equal(int32(NFSPort)))
			gomega.Expect(ports["rpc"]).To(gomega.Equal(int32(RPCPort)))
			gomega.Expect(ports["health"]).To(gomega.Equal(int32(HealthPort)))
		})

		ginkgo.It("should expose 9P port for ninep protocol", func() {
			service := manager.buildService("zerofs-pvc-12345", "pvc-12345", ProtocolNinep)

			ports := make(map[string]int32)
			for _, p := range service.Spec.Ports {
				ports[p.Name] = p.Port
			}
			gomega.Expect(ports["ninep"]).To(gomega.Equal(int32(NinepPort)))
		})

		ginkgo.It("should set correct labels on service", func() {
			service := manager.buildService("zerofs-pvc-12345", "pvc-12345", ProtocolNFS)

			labels := service.Labels
			gomega.Expect(labels[AppLabel]).To(gomega.Equal("zerofs-server"))
			gomega.Expect(labels[ComponentLabel]).To(gomega.Equal("server"))
			gomega.Expect(labels[VolumeLabel]).To(gomega.Equal("pvc-12345"))
			gomega.Expect(labels[ProtocolLabel]).To(gomega.Equal("nfs"))
		})
	})

	ginkgo.Context("DeleteZerofsDeployment", func() {
		var (
			fakeClient *fake.Clientset
			s3Mock     *managerMockS3Client
		)

		ginkgo.BeforeEach(func() {
			fakeClient = fake.NewSimpleClientset()
			manager.SetClient(fakeClient)
			s3Mock = &managerMockS3Client{}
			manager.newS3ClientFn = func(cfg S3ClientConfig) s3API { return s3Mock }
		})

		ginkgo.It("should delete kubernetes resources for an existing volume", func() {
			_, _, err := manager.CreateZerofsDeployment(
				context.Background(), "pvc-del-1",
				"s3://bucket/zerofs/volumes/pvc-del-1",
				ProtocolNFS, "", map[string]string{}, map[string]string{}, 1024)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			err = manager.DeleteZerofsDeployment(context.Background(), "pvc-del-1")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// Deployment, Service and Secret should all be gone.
			_, err = fakeClient.AppsV1().Deployments("default").Get(
				context.Background(), manager.GetDeploymentName("pvc-del-1"), metav1.GetOptions{})
			gomega.Expect(err).To(gomega.HaveOccurred())

			_, err = fakeClient.CoreV1().Services("default").Get(
				context.Background(), manager.GetServiceName("pvc-del-1"), metav1.GetOptions{})
			gomega.Expect(err).To(gomega.HaveOccurred())

			_, err = fakeClient.CoreV1().Secrets("default").Get(
				context.Background(), manager.GetSecretName("pvc-del-1"), metav1.GetOptions{})
			gomega.Expect(err).To(gomega.HaveOccurred())
		})

		ginkgo.It("should invoke S3 deletion with the correct bucket and prefix", func() {
			s3Mock.listPages = [][]types.Object{
				{types.Object{Key: aws.String("zerofs/volumes/pvc-del-2/data")}},
			}

			_, _, err := manager.CreateZerofsDeployment(
				context.Background(), "pvc-del-2",
				"s3://my-bucket/zerofs/volumes/pvc-del-2",
				ProtocolNFS, "", map[string]string{}, map[string]string{}, 1024)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			err = manager.DeleteZerofsDeployment(context.Background(), "pvc-del-2")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			gomega.Expect(s3Mock.listedBuckets).To(gomega.ContainElement("my-bucket"))
			gomega.Expect(s3Mock.listedPrefixes).To(gomega.ContainElement("zerofs/volumes/pvc-del-2/"))
			gomega.Expect(s3Mock.deleteRequests).To(gomega.HaveLen(1))
		})

		ginkgo.It("should use AWS credentials from the referenced secret when deleting S3 data", func() {
			awsSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "aws-creds", Namespace: "default"},
				Data: map[string][]byte{
					"awsAccessKeyID":     []byte("del-access-key"),
					"awsSecretAccessKey": []byte("del-secret-key"),
				},
			}
			_, err := fakeClient.CoreV1().Secrets("default").Create(
				context.Background(), awsSecret, metav1.CreateOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			var capturedCfg S3ClientConfig
			manager.newS3ClientFn = func(cfg S3ClientConfig) s3API {
				capturedCfg = cfg
				return s3Mock
			}

			params := map[string]string{"awsSecretName": "aws-creds"}
			_, _, err = manager.CreateZerofsDeployment(
				context.Background(), "pvc-del-3",
				"s3://creds-bucket/zerofs/volumes/pvc-del-3",
				ProtocolNFS, "", params, map[string]string{}, 1024)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			err = manager.DeleteZerofsDeployment(context.Background(), "pvc-del-3")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			gomega.Expect(capturedCfg.AccessKeyID).To(gomega.Equal("del-access-key"))
			gomega.Expect(capturedCfg.SecretAccessKey).To(gomega.Equal("del-secret-key"))
		})

		ginkgo.It("should use custom key names during S3 data deletion", func() {
			awsSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "aws-creds-custom", Namespace: "default"},
				Data: map[string][]byte{
					"my_key":    []byte("custom-del-access-key"),
					"my_secret": []byte("custom-del-secret-key"),
				},
			}
			_, err := fakeClient.CoreV1().Secrets("default").Create(
				context.Background(), awsSecret, metav1.CreateOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			var capturedCfg S3ClientConfig
			manager.newS3ClientFn = func(cfg S3ClientConfig) s3API {
				capturedCfg = cfg
				return s3Mock
			}

			params := map[string]string{
				"awsSecretName":         "aws-creds-custom",
				"awsAccessKeyIDKey":     "my_key",
				"awsSecretAccessKeyKey": "my_secret",
			}
			_, _, err = manager.CreateZerofsDeployment(
				context.Background(), "pvc-del-5",
				"s3://creds-bucket/zerofs/volumes/pvc-del-5",
				ProtocolNFS, "", params, map[string]string{}, 1024)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			err = manager.DeleteZerofsDeployment(context.Background(), "pvc-del-5")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			gomega.Expect(capturedCfg.AccessKeyID).To(gomega.Equal("custom-del-access-key"))
			gomega.Expect(capturedCfg.SecretAccessKey).To(gomega.Equal("custom-del-secret-key"))
		})

		ginkgo.It("should succeed (idempotent) when the volume does not exist", func() {
			err := manager.DeleteZerofsDeployment(context.Background(), "pvc-nonexistent")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			// No S3 calls should have been made.
			gomega.Expect(s3Mock.listedBuckets).To(gomega.BeEmpty())
		})

		ginkgo.It("should still delete K8s resources even if S3 deletion fails", func() {
			s3Mock.listErr = fmt.Errorf("simulated S3 list failure")

			_, _, err := manager.CreateZerofsDeployment(
				context.Background(), "pvc-del-4",
				"s3://fail-bucket/zerofs/volumes/pvc-del-4",
				ProtocolNFS, "", map[string]string{}, map[string]string{}, 1024)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// DeleteZerofsDeployment should NOT return the S3 error; it logs a warning instead.
			err = manager.DeleteZerofsDeployment(context.Background(), "pvc-del-4")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// K8s Deployment should still be gone.
			_, err = fakeClient.AppsV1().Deployments("default").Get(
				context.Background(), manager.GetDeploymentName("pvc-del-4"), metav1.GetOptions{})
			gomega.Expect(err).To(gomega.HaveOccurred())
		})
	})
})

// managerMockS3Client is a simple mock used in manager-level tests.
type managerMockS3Client struct {
	listPages      [][]types.Object
	listErr        error
	listCalls      int
	listedBuckets  []string
	listedPrefixes []string
	deleteRequests []*s3.DeleteObjectsInput
}

func (m *managerMockS3Client) ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	m.listedBuckets = append(m.listedBuckets, aws.ToString(params.Bucket))
	m.listedPrefixes = append(m.listedPrefixes, aws.ToString(params.Prefix))
	idx := m.listCalls
	m.listCalls++
	if idx >= len(m.listPages) {
		return &s3.ListObjectsV2Output{IsTruncated: aws.Bool(false)}, nil
	}
	truncated := idx < len(m.listPages)-1
	return &s3.ListObjectsV2Output{
		Contents:    m.listPages[idx],
		IsTruncated: aws.Bool(truncated),
	}, nil
}

func (m *managerMockS3Client) DeleteObjects(ctx context.Context, params *s3.DeleteObjectsInput, _ ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error) {
	m.deleteRequests = append(m.deleteRequests, params)
	return &s3.DeleteObjectsOutput{}, nil
}
