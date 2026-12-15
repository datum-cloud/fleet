package main

import (
	"flag"
	"testing"
)

// A dependency registers a kubeconfig flag on the process-wide flag set. The
// command must still accept its own kubeconfig flag.
func TestParseAcceptsKubeconfigBesideTheProcessWideFlag(t *testing.T) {
	if flag.CommandLine.Lookup("kubeconfig") == nil {
		t.Fatal("no dependency registers the process-wide kubeconfig flag; this test no longer guards the conflict")
	}
	o, err := parse("fleet-publish-image", []string{
		"--kubeconfig", "/synthetic/root.kubeconfig",
		"--provider-project", "provider", "--provider-uid", "provider-uid",
		"--consumer-project", "consumer", "--consumer-uid", "consumer-uid",
		"--provider-namespace", "catalog", "--consumer-namespace", "default",
		"--image", "example-image", "--image-uid", "image-uid", "--digest", "sha256:synthetic",
	})
	if err != nil {
		t.Fatal(err)
	}
	if o.kubeconfig != "/synthetic/root.kubeconfig" || o.provider.name != "provider" || o.consumer.uid != "consumer-uid" || o.image != "example-image" || o.digest != "sha256:synthetic" {
		t.Fatalf("parsed %+v", o)
	}
}

func TestParseRefusesMissingArguments(t *testing.T) {
	if _, err := parse("fleet-publish-image", []string{"--kubeconfig", "/synthetic/root.kubeconfig"}); err == nil {
		t.Fatal("parse accepted a command line with no image")
	}
}
