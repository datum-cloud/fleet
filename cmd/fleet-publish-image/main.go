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

func main() {
	var provider, consumer project
	var kubeconfig, providerNS, consumerNS, image, imageUID, digest string
	flag.StringVar(&kubeconfig, "kubeconfig", "", "explicit root Milo publisher kubeconfig")
	flag.StringVar(&provider.name, "provider-project", "", "provider project name")
	flag.StringVar(&provider.uid, "provider-uid", "", "expected provider project UID")
	flag.StringVar(&consumer.name, "consumer-project", "", "customer project name")
	flag.StringVar(&consumer.uid, "consumer-uid", "", "expected customer project UID")
	flag.StringVar(&providerNS, "provider-namespace", "", "provider catalog namespace")
	flag.StringVar(&consumerNS, "consumer-namespace", "", "destination namespace")
	flag.StringVar(&image, "image", "", "approved provider MachineImage name")
	flag.StringVar(&imageUID, "image-uid", "", "approved MachineImage UID")
	flag.StringVar(&digest, "digest", "", "approved SHA-256 artifact-manifest digest")
	flag.Parse()
	if flag.NArg() != 0 || kubeconfig == "" || len(validation.IsDNS1123Label(providerNS))+len(validation.IsDNS1123Label(consumerNS))+len(validation.IsDNS1123Subdomain(image)) != 0 || imageUID == "" || digest == "" {
		flag.Usage()
		os.Exit(2)
	}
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
