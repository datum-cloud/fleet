package main

import (
	"errors"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"go.datum.net/fleet/internal/projectdiscovery"
	"go.datum.net/fleet/internal/uuidcompletion"
)

func startUUIDCompleter(mgr manager.Manager, flags *managerFlags, cfg projectdiscovery.Config) error {
	path := flags.uuidCompleterKubeconfig
	if path == "" {
		return nil
	}
	if path == cfg.Discovery.DiscoveryKubeconfigPath || path == cfg.Discovery.ProjectKubeconfigPath {
		return errors.Join(errFlags, errors.New("--uuid-completer-kubeconfig must hold an identity of its own, not the manager's"))
	}
	if err := uuidcompletion.RegisterMetrics(); err != nil {
		return err
	}
	stage := "load"
	config, err := uuidCompleterConfig(path, flags.uuidCompleterProject)
	if err == nil {
		stage = "setup"
		err = uuidcompletion.Setup(mgr, config)
	}
	if err != nil {
		ctrl.Log.WithName("uuid-completer").Error(errUUIDCompleterCredential, "the UUID completer stays off until the manager restarts with a usable kubeconfig", "path", path, "stage", stage)
	}
	return nil
}

var errUUIDCompleterCredential = errors.New("the UUID completer kubeconfig is missing or malformed")

func uuidCompleterConfig(path, project string) (*rest.Config, error) {
	kubeconfig, err := clientcmd.LoadFromFile(path)
	if err != nil {
		return nil, err
	}
	if err := clientcmd.ResolveLocalPaths(kubeconfig); err != nil {
		return nil, err
	}
	config, err := clientcmd.NewDefaultClientConfig(*kubeconfig, nil).ClientConfig()
	if err != nil {
		return nil, err
	}
	return projectdiscovery.ProjectRESTConfig(config, project)
}
