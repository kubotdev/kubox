package k8s

import (
	"fmt"
	"os"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

type Options struct {
	Kubeconfig string
	Context    string
}

func ResolveContextName(opts Options) string {
	if opts.Context != "" {
		return opts.Context
	}
	loading := clientcmd.NewDefaultClientConfigLoadingRules()
	// Without this the --kubeconfig path is ignored and the default file's context wins.
	loading.ExplicitPath = opts.Kubeconfig
	cfg := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loading, nil)
	raw, err := cfg.RawConfig()
	if err != nil {
		return ""
	}
	return raw.CurrentContext
}

func BuildConfig(opts Options) (*rest.Config, error) {
	if opts.Kubeconfig != "" || opts.Context != "" {
		path := opts.Kubeconfig
		if path == "" {
			if env := os.Getenv("KUBECONFIG"); env != "" {
				path = env
			} else {
				path = clientcmd.NewDefaultPathOptions().GetDefaultFilename()
			}
		}
		cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			&clientcmd.ClientConfigLoadingRules{ExplicitPath: path},
			&clientcmd.ConfigOverrides{CurrentContext: opts.Context},
		).ClientConfig()
		if err != nil {
			return nil, fmt.Errorf("load kubeconfig: %w", err)
		}
		return cfg, nil
	}

	loading := clientcmd.NewDefaultClientConfigLoadingRules()
	if cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loading, nil).ClientConfig(); err == nil {
		return cfg, nil
	}
	if inCluster, err := rest.InClusterConfig(); err == nil {
		return inCluster, nil
	}
	return nil, fmt.Errorf("no cluster connection: set KUBECONFIG, pass --kubeconfig, or run inside a cluster")
}

func NewForConfig(cfg *rest.Config) (*kubernetes.Clientset, error) {
	cfg.WarningHandler = rest.NoWarnings{}
	return kubernetes.NewForConfig(cfg)
}
