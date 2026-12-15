package main

import (
	"net"
	"testing"
)

func TestTheRelayGoesOnlyToPublicAddresses(t *testing.T) {
	for address, want := range map[string]bool{
		"94.79.51.105": true, "127.0.0.1": false, "10.15.128.248": false,
		"172.17.0.1": false, "192.168.1.1": false, "169.254.169.254": false, "0.0.0.0": false,
	} {
		if got := public(net.ParseIP(address)); got != want {
			t.Errorf("%s: %v", address, got)
		}
	}
}
