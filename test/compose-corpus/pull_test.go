package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestTransientPull(t *testing.T) {
	tests := []struct {
		msg  string
		want bool
	}{
		{"exit status 1: Image adguard/adguardhome:latest Pulling short read: expected 32 bytes but got 0: unexpected EOF", true},
		{"exit status 1: Get \"https://registry-1.docker.io/v2/\": net/http: TLS handshake timeout", true},
		{"exit status 1: read tcp 10.0.0.1:5000: connection reset by peer", true},
		{"exit status 1: toomanyrequests: You have reached your pull rate limit", true},
		{"exit status 1: received unexpected HTTP status: 503 Service Unavailable", true},
		{"exit status 1: Error error from registry: retry-after: 688.612µs, allowed: 44000/minute", true},
		{"exit status 1: manifest unknown: manifest unknown", false},
		{"exit status 1: error from registry: denied, retry-after: 1s", false},
		{"exit status 1: pull access denied for nope/nope, repository does not exist", false},
		{"exit status 1: unauthorized: authentication required", false},
		{"exit status 1: no such file or directory", false},
	}
	for _, tt := range tests {
		if got := transientPull(errors.New(tt.msg)); got != tt.want {
			t.Errorf("transientPull(%q) = %v, want %v", tt.msg, got, tt.want)
		}
	}
}

// fakeCompose writes a docker compose stand-in that fails with the given
// stderr lines one call after another and succeeds after them.
func fakeCompose(t *testing.T, failures ...string) (*dockerCompose, string) {
	t.Helper()
	dir := t.TempDir()
	count := filepath.Join(dir, "calls")
	var script strings.Builder
	script.WriteString("#!/bin/sh\necho x >> '" + count + "'\nn=$(wc -l < '" + count + "')\n")
	for i, f := range failures {
		script.WriteString("[ \"$n\" -eq " + strconv.Itoa(i+1) + " ] && { echo '" + f + "' >&2; exit 1; }\n")
	}
	script.WriteString("exit 0\n")
	bin := filepath.Join(dir, "compose")
	if err := os.WriteFile(bin, []byte(script.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	d := &dockerCompose{bin: bin, work: dir}
	if err := os.MkdirAll(d.dir(&testCase{Name: "c"}), 0o755); err != nil {
		t.Fatal(err)
	}
	return d, count
}

func calls(t *testing.T, count string) int {
	t.Helper()
	b, err := os.ReadFile(count)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "x")
}

func TestPullRetriesTransientFailures(t *testing.T) {
	saved := pullWaits
	pullWaits = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { pullWaits = saved })
	c := &testCase{Name: "c"}

	d, count := fakeCompose(t, "short read: expected 32 bytes but got 0: unexpected EOF", "TLS handshake timeout")
	retried, err := d.pull(context.Background(), c)
	if err != nil || len(retried) != 2 || calls(t, count) != 3 {
		t.Errorf("two transient failures: retried %q, err %v, %d calls; want success after 3", retried, err, calls(t, count))
	}

	d, count = fakeCompose(t, "manifest unknown")
	retried, err = d.pull(context.Background(), c)
	if err == nil || len(retried) != 0 || calls(t, count) != 1 {
		t.Errorf("missing image: retried %q, err %v, %d calls; want one failed call", retried, err, calls(t, count))
	}

	d, count = fakeCompose(t, "unexpected EOF", "unexpected EOF", "unexpected EOF", "unexpected EOF")
	retried, err = d.pull(context.Background(), c)
	if err == nil || len(retried) != 3 || calls(t, count) != 4 {
		t.Errorf("lasting EOF: retried %q, err %v, %d calls; want a failure after 4", retried, err, calls(t, count))
	}
}
