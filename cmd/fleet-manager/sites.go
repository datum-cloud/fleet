package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"go.datum.net/fleet/internal/delivery"
	"go.datum.net/fleet/internal/site/siteapi"
)

// apiSite is one site the coordinator reaches over the site API, and the
// Devices it serves. The routing is explicit: the coordinator never infers
// which site serves a Device.
type apiSite struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	// TokenFile holds the site API bearer token. It is read on every
	// request, so a rotated token needs no restart.
	TokenFile string `json:"tokenFile"`
	// Devices are Device names in the provider project's Device namespace.
	Devices []string `json:"devices"`
}

func readAPISites(path string) ([]apiSite, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var config struct {
		Sites []apiSite `json:"sites"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return nil, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("the site API configuration is one JSON object")
	}
	if len(config.Sites) == 0 {
		return nil, errors.New("the site API configuration names no site")
	}
	for _, site := range config.Sites {
		if len(validation.IsDNS1123Label(site.Name)) != 0 || !filepath.IsAbs(site.TokenFile) || len(site.Devices) == 0 {
			return nil, errors.New("a site needs a DNS label name, an absolute token file path and the Devices it serves")
		}
		for _, device := range site.Devices {
			if len(validation.IsDNS1123Subdomain(device)) != 0 {
				return nil, fmt.Errorf("site %s: %q is not a Device name", site.Name, device)
			}
		}
	}
	return config.Sites, nil
}

// attachAPISites adds each site to the routing. A site name or a Device the
// routing already holds is refused: one site serves each Device.
func attachAPISites(sites *delivery.Sites, configured []apiSite) error {
	for _, config := range configured {
		if _, taken := sites.Sites[config.Name]; taken {
			return fmt.Errorf("site %s is configured twice", config.Name)
		}
		remote, err := siteapi.NewClient(config.URL, func() (string, error) { return readToken(config.TokenFile) }, &http.Client{Timeout: 30 * time.Second})
		if err != nil {
			return fmt.Errorf("site %s: %w", config.Name, err)
		}
		sites.Sites[config.Name] = remote
		for _, device := range config.Devices {
			if len(sites.Devices[device]) != 0 {
				return fmt.Errorf("Device %s is served by more than one site", device)
			}
			sites.Devices[device] = []string{config.Name}
		}
	}
	return nil
}
