package tunnel

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"testing"
)

// The server's own node goes through the agent's task checks, so a
// refusal reads like an agent's and nothing is dialled.
func TestLocalSwarmDial(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		_, _ = io.Copy(c, c)
		_ = c.Close()
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	gw := Endpoint{IP: netip.MustParseAddr("127.0.0.1"), Bridge: GatewayBridge}
	ok := ContainerInfo{Service: "app_web", OptIn: true, Running: true, ExposedTCP: map[int]bool{port: true}, Endpoints: []Endpoint{gw}}
	sw := &fakeSwarm{node: SwarmNode{Active: true, NodeID: "node1", Cluster: "cluster1"}, tasks: map[string]ContainerInfo{taskID('a'): ok}}
	l := NewLocalSwarm(sw)
	l.auth.allowLoopback = true
	l.auth.localAddrs = func() (map[netip.Addr]bool, error) { return map[netip.Addr]bool{}, nil }
	target := SwarmTarget{Cluster: "cluster1", Node: "node1", Service: "app_web", Tasks: []string{taskID('a')}}

	for _, tt := range []struct {
		name string
		t    SwarmTarget
		port int
		want error
	}{
		{"other node", SwarmTarget{Cluster: "cluster1", Node: "node2", Service: "app_web", Tasks: target.Tasks}, port, ErrNoSwarm},
		{"other service", SwarmTarget{Cluster: "cluster1", Node: "node1", Service: "app_db", Tasks: target.Tasks}, port, ErrNotService},
		{"port not exposed", target, 22, ErrPortNotExposed},
		{"no tasks", SwarmTarget{Cluster: "cluster1", Node: "node1", Service: "app_web"}, port, ErrBadSwarmTask},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := l.Dial(context.Background(), tt.t, tt.port)
			var refused DialRefused
			if !errors.As(err, &refused) || refused.Reason != tt.want.Error() {
				t.Fatalf("err = %v, want refusal %q", err, tt.want)
			}
		})
	}

	c, err := l.Dial(context.Background(), target, port)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := io.WriteString(c, "ping\n"); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || line != "ping\n" {
		t.Fatalf("echo = %q, %v", line, err)
	}
	if got := c.RemoteAddr().String(); got != "127.0.0.1:"+strconv.Itoa(port) {
		t.Fatalf("dialled %s", got)
	}
}

// Without the loopback allowance of tests, a task address that is one of
// the host's own addresses is never dialled.
func TestLocalSwarmRefusesHostAddress(t *testing.T) {
	gw := Endpoint{IP: netip.MustParseAddr("172.18.0.1"), Bridge: GatewayBridge}
	info := ContainerInfo{Service: "app_web", OptIn: true, Running: true, ExposedTCP: map[int]bool{80: true}, Endpoints: []Endpoint{gw}}
	sw := &fakeSwarm{node: SwarmNode{Active: true, NodeID: "node1"}, tasks: map[string]ContainerInfo{taskID('a'): info}}
	l := NewLocalSwarm(sw)
	l.auth.localAddrs = func() (map[netip.Addr]bool, error) {
		return map[netip.Addr]bool{netip.MustParseAddr("172.18.0.1"): true}, nil
	}
	_, err := l.Dial(context.Background(), SwarmTarget{Cluster: "c", Node: "node1", Service: "app_web", Tasks: []string{taskID('a')}}, 80)
	var refused DialRefused
	if !errors.As(err, &refused) || refused.Reason != ErrNoContainerIP.Error() {
		t.Fatalf("err = %v, want refusal %q", err, ErrNoContainerIP)
	}
}

func TestOnInterface(t *testing.T) {
	lo := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1}
	if !onInterface("lo", lo) {
		t.Skip("no loopback interface named lo")
	}
	for _, tt := range []struct {
		name  string
		ifc   string
		local net.Addr
	}{
		{"other address", "lo", &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 1}},
		{"missing interface", "docker_gwbridge_none", lo},
		{"not TCP", "lo", &net.UnixAddr{Name: "x", Net: "unix"}},
	} {
		if onInterface(tt.ifc, tt.local) {
			t.Errorf("%s: accepted", tt.name)
		}
	}
}
