package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.datum.net/fleet/internal/multiplane"
	"go.datum.net/fleet/internal/site"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func main() {
	ledger := flag.String("ledger", "", "site-owner ledger directory")
	root := flag.String("journal", "", "retained site store")
	kubeconfig := flag.String("initialize-site-journal", "", "explicit site-owner kubeconfig; initialize a new Kubernetes journal from reviewed virgin history")
	bootstrap := flag.String("bootstrap-site-journal", "", "explicit site-owner kubeconfig for attested exclusive first use only")
	fleet := flag.String("fleet-kubeconfig", "", "read-only provider project kubeconfig, required only for first use")
	credentialNamespace := flag.String("discover-credentials-in", "", "site-owner credential namespace for discovery during first use")
	flag.Parse()
	if !filepath.IsAbs(*ledger) || !filepath.IsAbs(*root) || flag.NArg() != 0 || (*bootstrap == "") != (*fleet == "") || *bootstrap != "" && *kubeconfig != "" || *credentialNamespace != "" && *bootstrap == "" {
		flag.Usage()
		os.Exit(2)
	}
	parse := site.ParseMemberDecision
	if *credentialNamespace != "" {
		parse = site.ParseDiscoveryDecision
	}
	decision, err := parse(os.Stdin)
	if *bootstrap != "" {
		*kubeconfig = *bootstrap
	}
	if err == nil && *kubeconfig != "" {
		cfg, configErr := clientcmd.BuildConfigFromFlags("", *kubeconfig)
		err = configErr
		if err == nil {
			var api dynamic.Interface
			api, err = dynamic.NewForConfig(cfg)
			if err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				journals := api.Resource(site.JournalResource).Namespace("fleet-coordination")
				if *bootstrap == "" {
					err = site.ConfirmJournalMember(ctx, journals, *ledger, *root, decision)
				} else {
					reader, readErr := multiplane.API(*fleet)
					if readErr != nil {
						err = readErr
					} else if *credentialNamespace != "" {
						var credentials client.Client
						credentials, err = client.New(cfg, client.Options{})
						if err == nil {
							err = site.BootstrapDiscoveredMember(ctx, journals, reader, credentials, *credentialNamespace, *ledger, *root, decision)
						}
					} else {
						err = site.BootstrapJournalMember(ctx, journals, reader, *ledger, *root, decision)
					}
				}
			}
		}
	} else if err == nil {
		err = site.ConfirmMember(*ledger, *root, decision)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
