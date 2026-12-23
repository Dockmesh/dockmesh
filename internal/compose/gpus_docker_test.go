//go:build dockertest

package compose

import (
	"encoding/json"
	"testing"

	"github.com/moby/moby/client"
)

// The compose engine passes GPU requests on as docker compose does. Docker
// checks them only when it starts the container, so the created container
// shows them on a machine without a GPU too; the deploy fails there.
func TestDockerGPURequests(t *testing.T) {
	const yaml = `services:
  web:
    image: IMAGE
    command: ["true"]
`
	for name, tc := range map[string]struct{ add, want string }{
		"all": {"    gpus: all\n",
			`[{"Driver":"","Count":-1,"DeviceIDs":null,"Capabilities":[["gpu"]],"Options":null}]`},
		"list": {"    gpus:\n      - driver: nvidia\n        count: 2\n        options: {a: b}\n",
			`[{"Driver":"nvidia","Count":2,"DeviceIDs":null,"Capabilities":[["gpu"]],"Options":{"a":"b"}}]`},
		"devices": {"    gpus:\n      - driver: nvidia\n        device_ids: [\"0\", \"3\"]\n",
			`[{"Driver":"nvidia","Count":0,"DeviceIDs":["0","3"],"Capabilities":[["gpu"]],"Options":null}]`},
		"reservation": {"    deploy:\n      resources:\n        reservations:\n          devices:\n            - driver: nvidia\n              count: 1\n              capabilities: [gpu, utility]\n",
			`[{"Driver":"nvidia","Count":1,"DeviceIDs":null,"Capabilities":[["gpu","utility"]],"Options":null}]`},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRealStack(t)
			_, err := s.deploy(EngineCompose, yaml+tc.add)
			t.Logf("deploy: %v", err)
			c, ok := s.containers()["web-1"]
			if !ok {
				t.Fatalf("no container was created: %v", err)
			}
			res, err := s.cli.ContainerInspect(s.ctx, c.ID, client.ContainerInspectOptions{})
			if err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(res.Container.HostConfig.DeviceRequests)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("device requests\n got %s\nwant %s", got, tc.want)
			}
		})
	}
}
