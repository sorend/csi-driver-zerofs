package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/sorend/csi-driver-zerofs/pkg/driver"
	"github.com/sorend/csi-driver-zerofs/pkg/zerofs"
	"github.com/spf13/cobra"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
)

var (
	driverName  string
	nodeID      string
	endpoint    string
	namespace   string
	kubeconfig  string
	workDir     string
	zerofsImage string
	sharedS3    zerofs.SharedS3
)

func init() {
	rootCmd.AddCommand(controllerCmd)
	rootCmd.AddCommand(nodeCmd)
	rootCmd.AddCommand(serverCmd)
	rootCmd.AddCommand(sanityCmd)

	controllerCmd.Flags().StringVar(&driverName, "driver-name", driver.DriverName, "name of the CSI driver")
	controllerCmd.Flags().StringVar(&endpoint, "endpoint", "unix:///csi/csi.sock", "CSI endpoint")
	controllerCmd.Flags().StringVar(&namespace, "namespace", "default", "namespace to run in")
	controllerCmd.Flags().StringVar(&kubeconfig, "kubeconfig", "", "path to kubeconfig file")
	controllerCmd.Flags().StringVar(&workDir, "work-dir", "/var/lib/zerofs-csi", "working directory")
	controllerCmd.Flags().StringVar(&zerofsImage, "zerofs-image", "ghcr.io/barre/zerofs:2.3.7", "ZeroFS server container image")
	controllerCmd.Flags().StringVar(&sharedS3.SecretName, "s3-secret-name", "", "shared credentials Secret for new volumes (enables shared S3 mode)")
	controllerCmd.Flags().StringVar(&sharedS3.Endpoint, "s3-endpoint", "", "shared S3 endpoint URL")
	controllerCmd.Flags().StringVar(&sharedS3.Region, "s3-region", "us-east-1", "shared S3 region")
	controllerCmd.Flags().BoolVar(&sharedS3.AllowHTTP, "s3-allow-http", false, "allow a plain HTTP shared S3 endpoint")

	nodeCmd.Flags().StringVar(&driverName, "driver-name", driver.DriverName, "name of the CSI driver")
	nodeCmd.Flags().StringVar(&nodeID, "node-id", "", "node ID")
	nodeCmd.Flags().StringVar(&endpoint, "endpoint", "unix:///csi/csi.sock", "CSI endpoint")

	serverCmd.Flags().StringVar(&namespace, "namespace", "default", "namespace")
	serverCmd.Flags().StringVar(&kubeconfig, "kubeconfig", "", "path to kubeconfig file")

	sanityCmd.Flags().StringVar(&driverName, "driver-name", driver.DriverName, "name of the CSI driver")
	sanityCmd.Flags().StringVar(&nodeID, "node-id", "", "node ID")
	sanityCmd.Flags().StringVar(&endpoint, "endpoint", "tcp://0.0.0.0:10000", "CSI endpoint")
	sanityCmd.Flags().StringVar(&namespace, "namespace", "default", "namespace to run in")
	sanityCmd.Flags().StringVar(&kubeconfig, "kubeconfig", "", "path to kubeconfig file")
	sanityCmd.Flags().StringVar(&workDir, "work-dir", "/var/lib/zerofs-csi", "working directory")
	sanityCmd.Flags().StringVar(&zerofsImage, "zerofs-image", "ghcr.io/barre/zerofs:2.3.7", "ZeroFS server container image")
}

var rootCmd = &cobra.Command{
	Use:   "csi-driver-zerofs",
	Short: "ZeroFS CSI Driver for Kubernetes",
}

var controllerCmd = &cobra.Command{
	Use:   "controller",
	Short: "Run the CSI controller service",
	RunE: func(cmd *cobra.Command, args []string) error {
		klog.Infof("Starting ZeroFS CSI Controller (driver: %s)", driverName)
		if err := sharedS3.Validate(); err != nil {
			return err
		}

		config, err := getKubeConfig()
		if err != nil {
			return fmt.Errorf("failed to get kubernetes config: %w", err)
		}

		k8sClient, err := kubernetes.NewForConfig(config)
		if err != nil {
			return fmt.Errorf("failed to create kubernetes client: %w", err)
		}

		drv := driver.NewDriver(&driver.DriverOptions{
			DriverName:  driverName,
			Endpoint:    endpoint,
			Namespace:   namespace,
			Kubeconfig:  kubeconfig,
			WorkDir:     workDir,
			ZerofsImage: zerofsImage,
			SharedS3:    sharedS3,
		})

		manager := drv.GetManager()
		if manager != nil {
			manager.SetClient(k8sClient)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if sharedS3.SecretName != "" {
			if err := manager.EnsureSharedConfig(ctx); err != nil {
				return err
			}
			go manager.RunSharedRollouts(ctx)
		}
		go manager.RunNinepFailover(ctx, driverName)

		go func() {
			sigCh := make(chan os.Signal, 1)
			signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
			<-sigCh
			klog.Info("Received termination signal, shutting down...")
			cancel()
		}()

		go func() {
			<-ctx.Done()
			drv.Stop()
		}()

		return drv.Run()
	},
}

var nodeCmd = &cobra.Command{
	Use:   "node",
	Short: "Run the CSI node service",
	RunE: func(cmd *cobra.Command, args []string) error {
		klog.Infof("Starting ZeroFS CSI Node Service (driver: %s, node: %s)", driverName, nodeID)

		drv := driver.NewDriver(&driver.DriverOptions{
			DriverName: driverName,
			NodeID:     nodeID,
			Endpoint:   endpoint,
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		go func() {
			sigCh := make(chan os.Signal, 1)
			signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
			<-sigCh
			klog.Info("Received termination signal, shutting down...")
			cancel()
		}()

		go func() {
			<-ctx.Done()
			drv.Stop()
		}()

		return drv.Run()
	},
}

// sanityCmd serves the identity, controller and node services on a single
// endpoint.  It exists so csi-sanity can drive the whole driver from one
// socket when running the test suite inside a cluster.
var sanityCmd = &cobra.Command{
	Use:   "sanity",
	Short: "Run the CSI identity, controller and node services on a single endpoint (for csi-sanity)",
	RunE: func(cmd *cobra.Command, args []string) error {
		klog.Infof("Starting ZeroFS CSI sanity service (driver: %s, node: %s)", driverName, nodeID)

		config, err := getKubeConfig()
		if err != nil {
			return fmt.Errorf("failed to get kubernetes config: %w", err)
		}

		k8sClient, err := kubernetes.NewForConfig(config)
		if err != nil {
			return fmt.Errorf("failed to create kubernetes client: %w", err)
		}

		drv := driver.NewDriver(&driver.DriverOptions{
			DriverName:  driverName,
			NodeID:      nodeID,
			Endpoint:    endpoint,
			Namespace:   namespace,
			Kubeconfig:  kubeconfig,
			WorkDir:     workDir,
			ZerofsImage: zerofsImage,
		})

		manager := drv.GetManager()
		if manager != nil {
			manager.SetClient(k8sClient)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		go func() {
			sigCh := make(chan os.Signal, 1)
			signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
			<-sigCh
			klog.Info("Received termination signal, shutting down...")
			cancel()
		}()

		go func() {
			<-ctx.Done()
			drv.Stop()
		}()

		return drv.Run()
	},
}

var serverCmd = &cobra.Command{
	Use:   "server",
	Short: "Run the ZeroFS server",
	RunE: func(cmd *cobra.Command, args []string) error {
		klog.Info("Starting ZeroFS server")

		config, err := getKubeConfig()
		if err != nil {
			return fmt.Errorf("failed to get kubernetes config: %w", err)
		}

		k8sClient, err := kubernetes.NewForConfig(config)
		if err != nil {
			return fmt.Errorf("failed to create kubernetes client: %w", err)
		}

		srv := zerofs.NewServer(k8sClient, namespace)
		return srv.Run(context.Background())
	},
}

func getKubeConfig() (*rest.Config, error) {
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	return rest.InClusterConfig()
}

func main() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
