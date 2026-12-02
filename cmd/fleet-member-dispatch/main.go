package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.datum.net/fleet/internal/coordination"
	auth "k8s.io/api/authorization/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	cell := flag.String("cell", "", "owner-selected cell")
	project := flag.String("project", "", "owner-selected provider project")
	ledger := flag.String("ledger", "", "read-only owner ledger directory")
	handoff := flag.String("handoff", "", "reconcile this handoff once and output the current launch")
	interval := flag.Duration("reconcile-interval", 0, "emit complete desired launch snapshots at this interval")
	workers := flag.String("worker-namespace", "", "exclusive namespace for launch accounts")
	listen := flag.String("review-listen", "", "serve authorization.k8s.io/v1 credential reviews on this address")
	cert := flag.String("tls-cert", "", "server certificate")
	key := flag.String("tls-key", "", "server key")
	ca := flag.String("client-ca", "", "private CA dedicated to this API server client")
	flag.Parse()
	modes := 0
	for _, enabled := range []bool{*handoff != "", *listen != "", *interval > 0} {
		if enabled {
			modes++
		}
	}
	if flag.NArg() != 0 || *cell == "" || *project == "" || !filepath.IsAbs(*ledger) || modes != 1 || *interval < 0 {
		return errors.New("select one of -handoff, -reconcile-interval or -review-listen and supply -cell, -project and absolute -ledger")
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	cfg.Timeout = 5 * time.Second
	api, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	view := coordination.Cell{API: api, Namespace: "fleet-coordination", Name: *cell}
	if *interval > 0 {
		encoder := json.NewEncoder(os.Stdout)
		for {
			launches, err := view.DesiredLaunches(context.Background(), *ledger, *project)
			if err != nil {
				return err
			}
			if err := encoder.Encode(launches); err != nil {
				return err
			}
			time.Sleep(*interval)
		}
	}
	if *handoff != "" {
		launch, err := view.CurrentLaunch(context.Background(), *ledger, *project, *handoff)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(launch)
	}
	if *workers == "" || *cert == "" || *key == "" || *ca == "" {
		return errors.New("review requires worker namespace, server keypair and dedicated client CA")
	}
	pem, err := os.ReadFile(*ca)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return errors.New("invalid client CA")
	}
	handler := reviewHandler(*workers, func(ctx context.Context, spec auth.SubjectAccessReviewSpec) bool {
		return view.AllowsCredential(ctx, *ledger, *project, *workers, spec)
	})
	server := http.Server{Addr: *listen, Handler: handler, ReadTimeout: 5 * time.Second, WriteTimeout: 15 * time.Second, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool}}
	return server.ListenAndServeTLS(*cert, *key)
}

func reviewHandler(workerNamespace string, allow func(context.Context, auth.SubjectAccessReviewSpec) bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/review" {
			http.NotFound(w, r)
			return
		}
		var review auth.SubjectAccessReview
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		if decoder.Decode(&review) != nil || decoder.Decode(new(any)) != io.EOF || review.APIVersion != "authorization.k8s.io/v1" || review.Kind != "SubjectAccessReview" {
			http.Error(w, "invalid review", 400)
			return
		}
		response := auth.SubjectAccessReview{TypeMeta: review.TypeMeta}
		attrs := review.Spec.ResourceAttributes
		if attrs != nil && attrs.Group == "" && attrs.Resource == "secrets" && strings.HasPrefix(review.Spec.User, "system:serviceaccount:"+workerNamespace+":") {
			response.Status.Allowed = allow(r.Context(), review.Spec)
			response.Status.Denied = !response.Status.Allowed
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	}
}
