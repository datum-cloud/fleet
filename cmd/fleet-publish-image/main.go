package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/tenancy"
	rmv1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
)

type project struct{ name, uid string }

// options are the command's inputs.
type options struct {
	provider, consumer                                          project
	kubeconfig, providerNS, consumerNS, image, imageUID, digest string
}

// parse reads the command line into its own flag set. A dependency registers
// a kubeconfig flag on the process-wide set, so defining one there panics.
func parse(name string, args []string) (options, error) {
	var o options
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.StringVar(&o.kubeconfig, "kubeconfig", "", "explicit root Milo publisher kubeconfig")
	flags.StringVar(&o.provider.name, "provider-project", "", "provider project name")
	flags.StringVar(&o.provider.uid, "provider-uid", "", "expected provider project UID")
	flags.StringVar(&o.consumer.name, "consumer-project", "", "customer project name")
	flags.StringVar(&o.consumer.uid, "consumer-uid", "", "expected customer project UID")
	flags.StringVar(&o.providerNS, "provider-namespace", "", "provider catalog namespace")
	flags.StringVar(&o.consumerNS, "consumer-namespace", "", "destination namespace")
	flags.StringVar(&o.image, "image", "", "approved provider MachineImage name")
	flags.StringVar(&o.imageUID, "image-uid", "", "approved MachineImage UID")
	flags.StringVar(&o.digest, "digest", "", "approved SHA-256 artifact-manifest digest")
	if err := flags.Parse(args); err != nil {
		return options{}, err
	}
	if flags.NArg() != 0 || o.kubeconfig == "" || len(validation.IsDNS1123Label(o.providerNS))+len(validation.IsDNS1123Label(o.consumerNS))+len(validation.IsDNS1123Subdomain(o.image)) != 0 || o.imageUID == "" || o.digest == "" {
		flags.Usage()
		return options{}, errors.New("missing or invalid arguments")
	}
	return o, nil
}

func main() {
	o, err := parse(os.Args[0], os.Args[1:])
	if err != nil {
		os.Exit(2)
	}
	provider, consumer := o.provider, o.consumer
	kubeconfig, providerNS, consumerNS, image, imageUID, digest := o.kubeconfig, o.providerNS, o.consumerNS, o.image, o.imageUID, o.digest
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := run(ctx, kubeconfig, provider, consumer, providerNS, consumerNS, image, imageUID, digest); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("Published %s (%s) to %s/%s\n", image, digest, consumer.name, consumerNS)
}

func verify(ctx context.Context, root client.Reader, authority string, provider, consumer project) error {
	if provider.name == consumer.name || provider.uid == consumer.uid {
		return errors.New("provider and consumer must be distinct projects")
	}
	for _, expected := range []project{provider, consumer} {
		if len(validation.IsDNS1123Subdomain(expected.name)) != 0 || expected.uid == "" {
			return errors.New("each project requires a valid name and expected UID")
		}
		identity, err := manager.ResolveProjectIdentity(ctx, root, authority, expected.name)
		if err != nil {
			return err
		}
		if string(identity.UID) != expected.uid {
			return fmt.Errorf("Milo Project %q UID differs from approval", expected.name)
		}
	}
	return nil
}

func run(ctx context.Context, kubeconfig string, provider, consumer project, providerNS, consumerNS, image, imageUID, digest string) error {
	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return err
	}
	endpoint, err := url.Parse(config.Host)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || (endpoint.Path != "" && endpoint.Path != "/") || endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.User != nil || config.Insecure {
		return errors.New("a TLS-verified HTTPS Milo root endpoint is required")
	}
	scheme := runtime.NewScheme()
	if err := rmv1.AddToScheme(scheme); err != nil {
		return err
	}
	if err := fleetv1.AddToScheme(scheme); err != nil {
		return err
	}
	newClient := func(config *rest.Config) (client.Client, error) {
		return client.New(config, client.Options{Scheme: scheme})
	}
	root, err := newClient(config)
	if err != nil {
		return err
	}
	if err := verify(ctx, root, endpoint.Host, provider, consumer); err != nil {
		return err
	}
	routed := func(name string) (client.Client, error) {
		route, err := manager.ProjectRESTConfig(config, name)
		if err != nil {
			return nil, err
		}
		return newClient(route)
	}
	providerAPI, err := routed(provider.name)
	if err != nil {
		return err
	}
	consumerAPI, err := routed(consumer.name)
	if err != nil {
		return err
	}
	publisher := catalog.Catalog{Publisher: tenancy.Project(provider.name), Namespace: providerNS}
	return publisher.PublishApproved(ctx, providerAPI, tenancy.Consumer{Ref: tenancy.Project(consumer.name), UID: types.UID(consumer.uid), Client: consumerAPI}, consumerNS, image, types.UID(imageUID), digest)
}
