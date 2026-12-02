package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.datum.net/fleet/internal/site"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

func main() {
	ledger := flag.String("ledger", "", "site-owner ledger directory")
	root := flag.String("journal", "", "retained site store")
	kubeconfig := flag.String("initialize-site-journal", "", "explicit site-owner kubeconfig; initialize a new Kubernetes journal from reviewed virgin history")
	flag.Parse()
	if !filepath.IsAbs(*ledger) || !filepath.IsAbs(*root) || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	decision, err := site.ParseMemberDecision(os.Stdin)
	if err == nil && *kubeconfig != "" {
		cfg, configErr := clientcmd.BuildConfigFromFlags("", *kubeconfig)
		err = configErr
		if err == nil {
			var api dynamic.Interface
			api, err = dynamic.NewForConfig(cfg)
			if err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				err = site.ConfirmJournalMember(ctx, api.Resource(site.JournalResource).Namespace("fleet-coordination"), *ledger, *root, decision)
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
