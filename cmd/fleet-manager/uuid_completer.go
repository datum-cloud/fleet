package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"go.datum.net/fleet/internal/projectdiscovery"
	"go.datum.net/fleet/internal/uuidcompletion"
)

type kubeconfigProblem string

const (
	kubeconfigNotFound          kubeconfigProblem = "not found"
	kubeconfigUnparsable        kubeconfigProblem = "parse"
	kubeconfigCA                kubeconfigProblem = "CA"
	kubeconfigClientCertificate kubeconfigProblem = "client certificate"
	kubeconfigOther             kubeconfigProblem = "other"
)

var errUUIDCompleterCredential = errors.New("the UUID completer kubeconfig is missing or malformed")

func startUUIDCompleter(mgr manager.Manager, flags *managerFlags, cfg projectdiscovery.Config) error {
	path := flags.uuidCompleterKubeconfig
	if path == "" {
		return nil
	}
	if sameFile(path, cfg.Discovery.DiscoveryKubeconfigPath) || sameFile(path, cfg.Discovery.ProjectKubeconfigPath) {
		return errors.Join(errFlags, errors.New("--uuid-completer-kubeconfig must hold an identity of its own, not the manager's"))
	}
	if err := uuidcompletion.RegisterMetrics(); err != nil {
		return err
	}
	config, problem := uuidCompleterConfig(path, flags.uuidCompleterProject)
	if problem == "" && uuidcompletion.Setup(mgr, config) != nil {
		problem = kubeconfigOther
	}
	if problem != "" {
		ctrl.Log.WithName("uuid-completer").Error(errUUIDCompleterCredential, "the UUID completer stays off until the manager restarts with a usable kubeconfig", "path", path, "category", string(problem))
	}
	return nil
}

func sameFile(left, right string) bool {
	if right == "" {
		return false
	}
	if filepath.Clean(left) == filepath.Clean(right) {
		return true
	}
	first, err := os.Stat(left)
	if err != nil {
		return false
	}
	second, err := os.Stat(right)
	return err == nil && os.SameFile(first, second)
}

func uuidCompleterConfig(path, project string) (*rest.Config, kubeconfigProblem) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, kubeconfigNotFound
	}
	if err != nil {
		return nil, kubeconfigOther
	}
	if _, err := clientcmd.Load(data); err != nil {
		return nil, kubeconfigUnparsable
	}
	kubeconfig, err := clientcmd.LoadFromFile(path)
	if err != nil {
		return nil, kubeconfigOther
	}
	if err := clientcmd.ResolveLocalPaths(kubeconfig); err != nil {
		return nil, kubeconfigOther
	}
	config, err := clientcmd.NewDefaultClientConfig(*kubeconfig, nil).ClientConfig()
	if err != nil {
		switch message := err.Error(); {
		case strings.Contains(message, "certificate-authority"):
			return nil, kubeconfigCA
		case strings.Contains(message, "client-cert"), strings.Contains(message, "client-key"):
			return nil, kubeconfigClientCertificate
		}
		return nil, kubeconfigOther
	}
	if problem := certificateProblem(config); problem != "" {
		return nil, problem
	}
	if config, err = projectdiscovery.ProjectRESTConfig(config, project); err != nil {
		return nil, kubeconfigOther
	}
	return config, ""
}

func certificateProblem(config *rest.Config) kubeconfigProblem {
	loaded := rest.CopyConfig(config)
	if err := rest.LoadTLSFiles(loaded); err != nil {
		return kubeconfigOther
	}
	if len(loaded.CAData) > 0 && !x509.NewCertPool().AppendCertsFromPEM(loaded.CAData) {
		return kubeconfigCA
	}
	if len(loaded.CertData) > 0 || len(loaded.KeyData) > 0 {
		if _, err := tls.X509KeyPair(loaded.CertData, loaded.KeyData); err != nil {
			return kubeconfigClientCertificate
		}
	}
	return ""
}
