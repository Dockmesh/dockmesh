package compose

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	composetypes "github.com/compose-spec/compose-go/v2/types"
)

var maskKey = strings.Repeat("k", 10) + strings.Repeat("z", 90)

func maskProject() *composetypes.Project {
	val := func(s string) *string { return &s }
	return &composetypes.Project{
		Name: "shop",
		Services: composetypes.Services{"postgres": {
			Name:        "postgres",
			Environment: composetypes.MappingWithEquals{"INLINE": val("inline-value"), "UNSET": nil},
			Ports:       []composetypes.ServicePortConfig{{Published: "8080", Target: 5432}},
			PostStart:   []composetypes.ServiceHook{{Environment: composetypes.MappingWithEquals{"H": val("hook-value")}}},
		}},
		Environment: composetypes.Mapping{
			"COMPOSE_PROJECT_NAME": "shop", "DB_PASSWORD": "hunter2-long", "DB_HOST": "postgres", "PORT": "8080",
			"ONE": "1", "DEBUG": "true", "PIN": "4711", "KEY": maskKey, "CR": "ab\rafter-return",
		},
		Secrets: composetypes.Secrets{"token": {Content: "first line\nsecond line"}},
		Configs: composetypes.Configs{"conf": {Content: "mode=inline"}},
	}
}

func TestMaskValues(t *testing.T) {
	const hook = "postgres hook exited with status 1: "
	for _, tc := range []struct{ name, in, want string }{
		{"environment", hook + "login hunter2-long failed", hook + "login ******** failed"},
		{"service environment", hook + "inline-value", hook + "********"},
		{"hook environment", hook + "hook-value", hook + "********"},
		{"secret by line", hook + "second line\nfirst line", hook + "********\n********"},
		{"config", hook + "read mode=inline", hook + "read ********"},
		{"short values and booleans stay", hook + "1 of 1 is true", hook + "1 of 1 is true"},
		{"four digits that are no port", hook + "pin 4711", hook + "pin ********"},
		{"service, stack and port stay", "service postgres of shop: port 8080 or 5432 is taken", "service postgres of shop: port 8080 or 5432 is taken"},
		{"cut at the start", hook + maskKey[40:] + " rest", hook + "******** rest"},
		{"cut at the end", hook + "ok\n" + maskKey[:40], hook + "ok\n********"},
		{"cut before the container note", `service "postgres" pre_start[0] exited with code 1: ` + maskKey[:40] + " (hook container 0123456789ab retained for inspection)",
			`service "postgres" pre_start[0] exited with code 1: ******** (hook container 0123456789ab retained for inspection)`},
		{"no output, so nothing was cut", "mount failed on " + maskKey[:40], "mount failed on " + maskKey[:40]},
		{"part after a carriage return", hook + "ok\nafter-return", hook + "ok\n********"},
		{"cut healthcheck output", ErrUnhealthy.Error() + ": " + maskKey[:40] + "…", ErrUnhealthy.Error() + ": ********…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := MaskValues(maskProject(), errors.New(tc.in)).Error(); got != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
	if got := MaskValues(maskProject(), errors.New("said old-password"), "old-password").Error(); got != "said ********" {
		t.Errorf("further value: %q", got)
	}
	const named = "postgres hook exited with status 1: bad"
	if got := MaskValues(maskProject(), errors.New(named), "postgres", "8080").Error(); got != named {
		t.Errorf("a further value hid the service name: %q", got)
	}
}

func TestMaskValuesKeepsTheError(t *testing.T) {
	if MaskValues(maskProject(), nil) != nil {
		t.Error("nil became an error")
	}
	plain := errors.New("no value in here")
	if got := MaskValues(maskProject(), plain); !errors.Is(got, plain) || got.Error() != plain.Error() {
		t.Errorf("an error without a value was replaced: %v", got)
	}
	err := MaskValues(maskProject(), fmt.Errorf("hunter2-long: %w", context.Canceled))
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("got %v", err)
	}
}
