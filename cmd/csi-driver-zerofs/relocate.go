package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sorend/csi-driver-zerofs/pkg/zerofs"
	"github.com/spf13/cobra"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

func newRelocateNinepCommand() *cobra.Command {
	var namespace, kubeconfigPath, kubeContext, source, target string
	var fenced bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "relocate-ninep VOLUME_HANDLE",
		Short: "Move a 9P volume server after fencing its source node",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !fenced {
				return fmt.Errorf("--confirm-source-fenced is required: ensure the old server and any old consumer cannot write; NotReady is not fencing")
			}
			if timeout <= 0 {
				return fmt.Errorf("--timeout must be positive")
			}
			rules := clientcmd.NewDefaultClientConfigLoadingRules()
			rules.ExplicitPath = kubeconfigPath
			config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: kubeContext}).ClientConfig()
			if err != nil {
				return fmt.Errorf("load kubeconfig: %w", err)
			}
			client, err := kubernetes.NewForConfig(config)
			if err != nil {
				return fmt.Errorf("create Kubernetes client: %w", err)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			manager := zerofs.NewManager(namespace, "", "")
			manager.SetClient(client)
			if err := manager.RelocateNinepVolume(ctx, args[0], source, target, fenced); err != nil {
				return err
			}
			cmd.Printf("9P server configured for %s; wait for its Deployment to become ready before remounting\n", target)
			return nil
		},
	}
	cmd.Flags().StringVar(&namespace, "namespace", "zerofs-csi", "namespace containing the ZeroFS server Deployment")
	cmd.Flags().StringVar(&kubeconfigPath, "kubeconfig", "", "path to the operator's kubeconfig")
	cmd.Flags().StringVar(&kubeContext, "context", "", "kubeconfig context (defaults to the current context)")
	cmd.Flags().StringVar(&source, "source-node", "", "node the server is currently pinned to")
	cmd.Flags().StringVar(&target, "target-node", "", "healthy node to move the server to")
	cmd.Flags().BoolVar(&fenced, "confirm-source-fenced", false, "attest that the old server and any old consumer can no longer write")
	cmd.Flags().DurationVar(&timeout, "timeout", 2*time.Minute, "maximum time to drain and repin the server")
	_ = cmd.MarkFlagRequired("source-node")
	_ = cmd.MarkFlagRequired("target-node")
	return cmd
}
