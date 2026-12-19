package main

import "testing"

func TestTunnelURL(t *testing.T) {
	tests := []struct{ in, want string }{
		{"wss://main:8443/connect", "wss://main:8443/tunnel"},
		{"wss://main:8443/connect/", "wss://main:8443/tunnel"},
		{"wss://edge.example.com/dockmesh/connect", "wss://edge.example.com/dockmesh/tunnel"},
		{"wss://main:8443", "wss://main:8443/tunnel"},
	}
	for _, tt := range tests {
		got, err := tunnelURL(tt.in)
		if err != nil || got != tt.want {
			t.Errorf("tunnelURL(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
		}
	}
}
