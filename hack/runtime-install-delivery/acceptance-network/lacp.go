package acceptancenetwork

import (
	"errors"
	"fmt"
	"net"
	"time"

	"go.datum.net/fleet/internal/hostnetwork"
)

type LACPMember struct {
	PermanentMAC string
	PartnerPort  int
	AggregatorID int
	Synchronized bool
	Collecting   bool
	Distributing bool
}

type LACPSnapshot struct {
	ObservedAt    time.Time
	BootID        string
	PartnerSystem string
	Members       []LACPMember
}

func CheckLACPSnapshot(network hostnetwork.Resolved, snapshot LACPSnapshot, bootID string, now time.Time, maxAge time.Duration) error {
	if bootID == "" || snapshot.BootID != bootID || now.IsZero() || maxAge <= 0 || snapshot.ObservedAt.IsZero() || snapshot.ObservedAt.After(now) || now.Sub(snapshot.ObservedAt) > maxAge {
		return errors.New("missing, stale or different-boot LACP observation")
	}
	partner, err := net.ParseMAC(snapshot.PartnerSystem)
	if err != nil || len(partner) != 6 || partner[0]&1 != 0 || snapshot.PartnerSystem == "00:00:00:00:00:00" || partner.String() != snapshot.PartnerSystem {
		return errors.New("missing or invalid LACP partner system")
	}
	if len(network.Bonds) != 1 || network.Bonds[0].Mode != "802.3ad" || len(network.Bonds[0].Members) < 2 || len(snapshot.Members) != len(network.Bonds[0].Members) {
		return errors.New("LACP member count differs from retained bond")
	}
	want := map[string]bool{}
	physicalByName := map[string]string{}
	physicalMACs := map[string]bool{}
	for _, physical := range network.PhysicalLinks {
		mac, err := net.ParseMAC(physical.PermanentMAC)
		if err != nil || len(mac) != 6 || mac[0]&1 != 0 || mac.String() != physical.PermanentMAC || physical.PermanentMAC == "00:00:00:00:00:00" || physical.Name == "" || physicalByName[physical.Name] != "" || physicalMACs[physical.PermanentMAC] {
			return errors.New("ambiguous or invalid retained physical identity")
		}
		physicalByName[physical.Name] = physical.PermanentMAC
		physicalMACs[physical.PermanentMAC] = true
	}
	for _, member := range network.Bonds[0].Members {
		mac := physicalByName[member]
		if mac == "" || want[mac] {
			return errors.New("ambiguous or missing retained physical member")
		}
		want[mac] = true
	}
	ports := map[int]bool{}
	aggregator := 0
	for _, member := range snapshot.Members {
		if !want[member.PermanentMAC] || member.PartnerPort <= 0 || member.PartnerPort > 65535 || ports[member.PartnerPort] || member.AggregatorID <= 0 || !member.Synchronized || !member.Collecting || !member.Distributing {
			return fmt.Errorf("member %s not uniquely negotiated and forwarding", member.PermanentMAC)
		}
		if aggregator != 0 && member.AggregatorID != aggregator {
			return errors.New("members belong to different aggregators")
		}
		aggregator = member.AggregatorID
		delete(want, member.PermanentMAC)
		ports[member.PartnerPort] = true
	}
	return nil
}
