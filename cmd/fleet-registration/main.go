package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/projectdiscovery"
	"go.datum.net/fleet/internal/registration"
	resourcemanager "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
	services "go.miloapis.com/service-catalog/api/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody/creatorwebhook"
	"go.datum.net/fleet/internal/machineadmission"
	"go.datum.net/fleet/internal/powerwebhook"
)

type options struct {
	configFile, providers, powerWriter, uuidCompleter string
	cert, key, clientCA, clients, projectors          string
	zap                                               zap.Options
}

func bindFlags(flags *flag.FlagSet) *options {
	o := &options{}
	flags.StringVar(&o.configFile, "config", "", "Fleet manager discovery configuration")
	flags.StringVar(&o.providers, "provider-projects", "", "complete comma-separated provider scope searched for duplicate hardware identity")
	flags.StringVar(&o.powerWriter, "machine-power-writer", "", "username of the manager's Milo identity, the only writer of Machine status.power and of Installation status, and the only remover of the Machine protection finalizer, which is also refused every change to registered capacity; empty refuses power changes, Installation status writes and finalizer removal")
	flags.StringVar(&o.cert, "tls-cert", "/etc/fleet/registration/tls.crt", "serving certificate")
	flags.StringVar(&o.key, "tls-key", "/etc/fleet/registration/tls.key", "serving key")
	flags.StringVar(&o.clientCA, "client-ca", "/etc/fleet/registration/client-ca.crt", "CA dedicated to trusted API-server webhook clients")
	flags.StringVar(&o.clients, "client-identities", "", "required comma-separated subjects of the API-server webhook client certificates; any other certificate is refused")
	flags.StringVar(&o.projectors, "capacity-projectors", "", "required comma-separated usernames of the capacity projector, the only writer of registered capacity status")
	flags.StringVar(&o.uuidCompleter, "uuid-completer", "", "username of the only identity that may complete a Device system UUID; every other caller is refused, whatever its permissions; empty leaves completion to any caller with the completeuuid permission")
	o.zap.BindFlags(flags)
	return o
}

func main() {
	o := bindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&o.zap)))
	if err := run(ctrl.SetupSignalHandler(), o); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func (o *options) handler(authority string, projects []string, root client.Client, template *rest.Config, scheme *runtime.Scheme) *registration.Handler {
	handler := registration.NewHandler(authority, projects, root, template, scheme)
	handler.Projectors = list(o.projectors)
	handler.UUIDCompleter = o.uuidCompleter
	if o.powerWriter != "" {
		handler.Managers = []string{o.powerWriter}
	}
	return handler
}

func run(ctx context.Context, o *options) error {
	config, err := projectdiscovery.LoadConfig(o.configFile)
	if err != nil {
		return err
	}
	projects, err := providerScope(o.providers)
	if err != nil {
		return err
	}
	if err := separateCompleter(o.uuidCompleter, o.powerWriter, list(o.projectors)); err != nil {
		return err
	}
	if err := namedProjectors(list(o.projectors)); err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme, resourcemanager.AddToScheme, services.AddToScheme} {
		if err := add(scheme); err != nil {
			return err
		}
	}
	rootConfig, err := clientcmd.BuildConfigFromFlags("", config.Discovery.DiscoveryKubeconfigPath)
	if err != nil {
		return err
	}
	root, err := client.New(rootConfig, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	template := rootConfig
	if config.Discovery.ProjectKubeconfigPath != "" {
		template, err = clientcmd.BuildConfigFromFlags("", config.Discovery.ProjectKubeconfigPath)
		if err != nil {
			return err
		}
	}
	handler := o.handler(config.AuthorityID, projects, root, template, scheme)
	tlsConfig, err := webhookTLS(o.clientCA, list(o.clients))
	if err != nil {
		return err
	}
	server := webhookServer(handler.Transport(&creatorwebhook.Handler{Projects: projects, Resources: creatorwebhook.Resources, Reviewer: handler}, &powerwebhook.Handler{Writer: o.powerWriter}, &machineadmission.Protector{Remover: o.powerWriter}), tlsConfig, ctrl.Log.WithName("registration"))
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	err = server.ListenAndServeTLS(o.cert, o.key)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func webhookServer(handler http.Handler, tlsConfig *tls.Config, logger logr.Logger) *http.Server {
	return &http.Server{Addr: ":9443", Handler: http.MaxBytesHandler(handler, 2<<20), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 20 * time.Second, TLSConfig: tlsConfig, ErrorLog: serverErrorLog(logger)}
}

// projectorPlaceholder is the value config/base/registration ships for
// --capacity-projectors.
const projectorPlaceholder = "replace-with-capacity-projector"

// namedProjectors refuses a start that would deny every status write to
// registered capacity: with no projector named, or with the base manifest's
// placeholder left in place.
func namedProjectors(projectors []string) error {
	if len(projectors) == 0 {
		return errors.New("--capacity-projectors must name the capacity projector: without it every status write to registered capacity is refused")
	}
	if slices.Contains(projectors, projectorPlaceholder) {
		return fmt.Errorf("--capacity-projectors still holds the placeholder %q: set it to the capacity projector's username", projectorPlaceholder)
	}
	return nil
}

func separateCompleter(completer, powerWriter string, projectors []string) error {
	if completer == "" {
		return nil
	}
	if strings.TrimSpace(completer) != completer {
		return errors.New("--uuid-completer must be an exact username")
	}
	if completer == powerWriter || slices.Contains(projectors, completer) {
		return errors.New("--uuid-completer must be an identity of its own, not the manager's or a capacity projector's")
	}
	return nil
}

func providerScope(providers string) ([]string, error) {
	projects := strings.Split(providers, ",")
	sort.Strings(projects)
	for index, name := range projects {
		if name == "" || strings.TrimSpace(name) != name || (index > 0 && projects[index-1] == name) {
			return nil, errors.New("a nonempty, unique provider scope is required")
		}
	}
	return projects, nil
}

func list(value string) []string {
	var out []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// webhookTLS accepts only clients whose certificate chains to the dedicated
// client CA and whose subject common name is one of the configured API
// server identities. Any other certificate is refused during the handshake,
// before a request is read.
func webhookTLS(clientCA string, identities []string) (*tls.Config, error) {
	if len(identities) == 0 {
		return nil, errors.New("--client-identities must name the API-server webhook clients")
	}
	caBytes, err := os.ReadFile(clientCA)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caBytes) {
		return nil, errors.New("API-server client CA is invalid")
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 || !slices.Contains(identities, state.PeerCertificates[0].Subject.CommonName) {
				return errors.New("the client certificate is not a configured API-server webhook client")
			}
			return nil
		}}, nil
}
