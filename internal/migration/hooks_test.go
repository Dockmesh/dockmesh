package migration

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/host"
)

type hookHost struct {
	host.Host
	exitCode int
	output   string
	execErr  error
	ran      []string
}

func (h *hookHost) StackStatus(context.Context, string) ([]compose.StatusEntry, error) {
	return []compose.StatusEntry{{Service: "db", State: "running", ContainerID: "c1"}}, nil
}

func (h *hookHost) ContainerExec(_ context.Context, id string, cmd []string) ([]byte, int, error) {
	h.ran = append(h.ran, id+": "+strings.Join(cmd, " "))
	return []byte(h.output), h.exitCode, h.execErr
}

func TestExecuteHookChecksExitCode(t *testing.T) {
	cases := []struct {
		name    string
		host    *hookHost
		wantErr string
	}{
		{"exit 0", &hookHost{output: "dumped"}, ""},
		{"non-zero exit fails", &hookHost{exitCode: 3, output: "PGPASSWORD=secret pg_dump: connection refused\n"}, "exited with code 3 (output in the server log)"},
		{"exec error", &hookHost{execErr: errors.New("agent gone")}, "exec: agent gone"},
	}
	s := &Service{}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := s.executeHook(context.Background(), c.host, &Migration{StackName: "web"}, "pre_dump", "pg_dump -f /dump")
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), c.wantErr) || strings.Contains(err.Error(), "secret") {
				t.Fatalf("err = %v, want it to contain %q and no hook output", err, c.wantErr)
			}
			if len(c.host.ran) != 1 || c.host.ran[0] != "c1: sh -c pg_dump -f /dump" {
				t.Fatalf("ran %q", c.host.ran)
			}
		})
	}
}

func TestOutputTailKeepsTheEnd(t *testing.T) {
	long := strings.Repeat("x", 600) + "the error"
	got := outputTail([]byte(long))
	if !strings.HasSuffix(got, "the error") || len(got) > 510 {
		t.Fatalf("outputTail = %q (%d bytes)", got, len(got))
	}
}

// A hook runs in the container that is there now, which can still mount
// what an admin's earlier version of the stack file did.
func TestHookAsksAboutTheRunningContainer(t *testing.T) {
	h := &fakeHost{id: "agent0", deployed: true}
	refused := errors.New("not for you")
	s := &Service{}
	var asked string
	s.SetMountCheck(func(_ context.Context, hostID string, m compose.Mounts, userID string) error {
		asked = hostID + " " + strings.Join(m.Containers, ",") + " " + userID
		return refused
	})
	err := s.executeHook(context.Background(), h, &Migration{StackName: "web", InitiatedBy: "u1"}, "pre_dump", "cat /d/key")
	if !errors.Is(err, refused) || len(h.execs) != 0 {
		t.Errorf("err %v, ran %q", err, h.execs)
	}
	if asked != "agent0 agent0-web u1" {
		t.Errorf("asked %q", asked)
	}
}
