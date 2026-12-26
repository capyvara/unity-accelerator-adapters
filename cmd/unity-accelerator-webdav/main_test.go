package main

import "testing"

func TestAllowedListener(t *testing.T) {
	for address, allowed := range map[string]bool{
		"127.0.0.1": true, "10.0.2.3": true, "172.21.8.3": true, "192.168.1.1": true,
		"0.0.0.0": false, "::": false, "8.8.8.8": false, "localhost": false,
	} {
		if allowedListener(address) != allowed {
			t.Error(address)
		}
	}
}
