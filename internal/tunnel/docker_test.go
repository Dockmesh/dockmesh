package tunnel

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/moby/moby/client"
)

// TestSwarmTaskOnDocker dials the tasks of the service named by
// DOCKMESH_TEST_SWARM_SERVICE on this node through the tunnel, against the
// local Docker daemon. It binds to docker_gwbridge, so it needs root.
// DOCKMESH_TEST_SWARM_PORT is the task port (default 80);
// DOCKMESH_TEST_SWARM_FAKE optionally names a standalone container that
// copies the service's labels, which a grant must not reach.
func TestSwarmTaskOnDocker(t *testing.T) {
	service := os.Getenv("DOCKMESH_TEST_SWARM_SERVICE")
	if service == "" {
		t.Skip("DOCKMESH_TEST_SWARM_SERVICE is not set")
	}
	port := 80
	if p := os.Getenv("DOCKMESH_TEST_SWARM_PORT"); p != "" {
		var err error
		if port, err = strconv.Atoi(p); err != nil {
			t.Fatal("DOCKMESH_TEST_SWARM_PORT is not a port")
		}
	}
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ctx := context.Background()
	d := DockerResolver{Client: cli}
	node, err := d.Node(ctx)
	if err != nil || !node.Active {
		t.Fatalf("node = %+v, %v", node, err)
	}
	list, err := cli.ContainerList(ctx, client.ContainerListOptions{Filters: client.Filters{}.Add("label", ServiceLabel+"="+service).Add("label", "com.docker.swarm.task.id")})
	if err != nil {
		t.Fatal(err)
	}
	var tasks []string
	for _, c := range list.Items {
		tasks = append(tasks, c.ID)
	}
	if len(tasks) == 0 {
		t.Fatalf("no running task of %s on this node", service)
	}
	h := startAuthHarness(t, &Authorizer{Resolver: d, Swarm: d})
	target := SwarmTarget{Cluster: node.Cluster, Node: node.NodeID, Service: service, Tasks: tasks}
	// A worker doesn't know the cluster ID, and its agent doesn't check it.
	if target.Cluster == "" {
		target.Cluster = "worker"
	}
	for i := range 2 * len(tasks) {
		c, err := h.srv.DialSwarm(ctx, "a1", target, port)
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		_, _ = io.WriteString(c, "GET / HTTP/1.0\r\nHost: test\r\n\r\n")
		line, err := bufio.NewReader(c).ReadString('\n')
		_ = c.Close()
		if err != nil || !strings.HasPrefix(line, "HTTP/1.1 200") {
			t.Fatalf("dial %d: status line %q, %v", i, line, err)
		}
	}
	t.Logf("node %s (cluster %q): %d tasks, %d dials answered 200", node.NodeID, node.Cluster, len(tasks), 2*len(tasks))

	refused := func(name string, tg SwarmTarget, p int, want error) {
		t.Helper()
		_, err := h.srv.DialSwarm(ctx, "a1", tg, p)
		var r DialRefused
		if !errors.As(err, &r) || r.Reason != want.Error() {
			t.Errorf("%s: err = %v, want refusal %q", name, err, want)
			return
		}
		t.Logf("%s: refused: %s", name, r.Reason)
	}
	other := target
	other.Node = "othernode0000000000000000"
	refused("other node", other, port, ErrNoSwarm)
	refused("port not allowed", target, 22, ErrPortNotExposed)
	wrong := target
	wrong.Service = service + "x"
	refused("other service", wrong, port, ErrNotService)
	if fake := os.Getenv("DOCKMESH_TEST_SWARM_FAKE"); fake != "" {
		res, err := cli.ContainerInspect(ctx, fake, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		faked := target
		faked.Tasks = []string{res.Container.ID}
		refused("standalone container with the service's labels", faked, port, ErrNoContainerIP)
	}
}

// TestContainerOnDocker dials DOCKMESH_TEST_TUNNEL_CONTAINER on
// DOCKMESH_TEST_TUNNEL_PORT through the tunnel, against the local Docker
// daemon, as root.
func TestContainerOnDocker(t *testing.T) {
	name := os.Getenv("DOCKMESH_TEST_TUNNEL_CONTAINER")
	if name == "" {
		t.Skip("DOCKMESH_TEST_TUNNEL_CONTAINER is not set")
	}
	port, err := strconv.Atoi(os.Getenv("DOCKMESH_TEST_TUNNEL_PORT"))
	if err != nil {
		t.Fatal("DOCKMESH_TEST_TUNNEL_PORT is not a port")
	}
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	h := startAuthHarness(t, &Authorizer{Resolver: DockerResolver{Client: cli}})
	c, err := h.srv.Dial(context.Background(), "a1", name, port)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = io.WriteString(c, "GET / HTTP/1.0\r\nHost: test\r\n\r\n")
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "HTTP/1.") {
		t.Fatalf("status line %q, %v", line, err)
	}
	t.Logf("%s:%d answered %q", name, port, strings.TrimSpace(line))
}

// TestLocalSwarmOnDocker is the server's own node: it dials the running
// tasks of DOCKMESH_TEST_LOCAL_SWARM_SERVICE on port 80 without the device
// bind, against the local Docker. Run it as a user without CAP_NET_RAW.
func TestLocalSwarmOnDocker(t *testing.T) {
	service := os.Getenv("DOCKMESH_TEST_LOCAL_SWARM_SERVICE")
	if service == "" {
		t.Skip("DOCKMESH_TEST_LOCAL_SWARM_SERVICE is not set")
	}
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ctx := context.Background()
	d := DockerResolver{Client: cli}
	node, err := d.Node(ctx)
	if err != nil || !node.Active {
		t.Fatalf("node = %+v, %v", node, err)
	}
	list, err := cli.ContainerList(ctx, client.ContainerListOptions{Filters: client.Filters{}.Add("label", ServiceLabel+"="+service).Add("label", "com.docker.swarm.task.id")})
	if err != nil {
		t.Fatal(err)
	}
	var tasks []string
	for _, c := range list.Items {
		tasks = append(tasks, c.ID)
	}
	if len(tasks) == 0 {
		t.Fatalf("no running task of %s on this node", service)
	}
	l := NewLocalSwarm(d)
	target := SwarmTarget{Cluster: node.Cluster, Node: node.NodeID, Service: service, Tasks: tasks}
	for i := range 2 * len(tasks) {
		c, err := l.Dial(ctx, target, 80)
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		if !onInterface(GatewayBridge, c.LocalAddr()) {
			t.Fatalf("dial %d left from %s, not %s", i, c.LocalAddr(), GatewayBridge)
		}
		_, _ = io.WriteString(c, "GET / HTTP/1.0\r\nHost: test\r\n\r\n")
		line, err := bufio.NewReader(c).ReadString('\n')
		_ = c.Close()
		if err != nil || !strings.HasPrefix(line, "HTTP/1.") || !strings.Contains(line, " 200 ") {
			t.Fatalf("dial %d: status line %q, %v", i, line, err)
		}
		t.Logf("dial %d: %s -> %s: %s", i, c.LocalAddr(), c.RemoteAddr(), strings.TrimSpace(line))
	}
	other := target
	other.Node = "othernode0000000000000000"
	if _, err := l.Dial(ctx, other, 80); err == nil || !strings.Contains(err.Error(), ErrNoSwarm.Error()) {
		t.Errorf("other node: err = %v", err)
	}
	if fake := os.Getenv("DOCKMESH_TEST_SWARM_FAKE"); fake != "" {
		res, err := cli.ContainerInspect(ctx, fake, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		faked := target
		faked.Tasks = []string{res.Container.ID}
		_, err = l.Dial(ctx, faked, 80)
		t.Logf("standalone container with the service's labels named in the target: %v", err)
	}
}
