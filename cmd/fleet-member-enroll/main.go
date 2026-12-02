package main

import (
	"flag"
	"fmt"
	"go.datum.net/fleet/internal/site"
	"os"
	"path/filepath"
)

func main() {
	ledger := flag.String("ledger", "", "site-owner ledger directory")
	root := flag.String("journal", "", "retained site store")
	flag.Parse()
	if !filepath.IsAbs(*ledger) || !filepath.IsAbs(*root) || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	decision, err := site.ParseMemberDecision(os.Stdin)
	if err == nil {
		err = site.ConfirmMember(*ledger, *root, decision)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
