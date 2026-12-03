package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"go.datum.net/fleet/internal/coordination"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

const namespace = "fleet-coordination"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	var pins coordination.FencePins
	flag.StringVar(&pins.Cell, "cell", "", "exact member name")
	flag.StringVar(&pins.Project, "project", "", "exact provider project")
	flag.StringVar(&pins.Device, "device", "", "namespace/name of Device")
	flag.StringVar(&pins.UID, "device-uid", "", "owner-verified Device UID")
	flag.StringVar(&pins.AuthorityUID, "authority-uid", "", "owner-verified singleton UID")
	flag.StringVar(&pins.JournalUID, "journal-uid", "", "owner-verified journal UID")
	flag.StringVar(&pins.EnrollmentID, "journal-binding", "", "owner-verified journal binding ID")
	image := flag.String("render-member", "", "render offline with this immutable member image; do not connect")
	hub := flag.Bool("render-hub-report", false, "render the separate report for propagation; do not connect")
	flag.Parse()
	ns, device, ok := strings.Cut(pins.Device, "/")
	if flag.NArg() != 0 || !ok || len(validation.IsDNS1123Label(ns)) != 0 || len(validation.IsDNS1123Subdomain(device)) != 0 || len(validation.IsDNS1123Label(pins.Cell)) != 0 || pins.Project == "" || pins.UID == "" || pins.AuthorityUID == "" || pins.JournalUID == "" || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(pins.EnrollmentID) {
		return errors.New("exact owner-reviewed observer pins required")
	}
	if *hub {
		if *image != "" {
			return errors.New("choose one rendering destination")
		}
		return json.NewEncoder(os.Stdout).Encode(hubReport(pins))
	}
	if *image != "" {
		if !regexp.MustCompile(`^[a-z0-9./:_-]+@sha256:[a-f0-9]{64}$`).MatchString(*image) {
			return errors.New("digest-pinned image required")
		}
		return json.NewEncoder(os.Stdout).Encode(memberBundle(pins, *image))
	}
	config, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	config.Timeout = 5 * time.Second
	api, err := dynamic.NewForConfig(config)
	if err != nil {
		return err
	}
	cell := coordination.Cell{API: api, Name: pins.Cell, Namespace: namespace}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if err := cell.PublishPinnedFence(ctx, pins); err != nil && ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "fence report unavailable")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
