package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func sideWith(f fields, probes map[string]probeResult) *side {
	return &side{obs: &observation{objects: map[string]fields{"service web": f}}, probes: probes}
}

func TestJudge(t *testing.T) {
	c := &testCase{Name: "x", Probes: []probe{{Name: "p"}}}
	works := map[string]probeResult{"p": {OK: true}}
	ref := sideWith(fields{"init": true, "user": "1"}, works)
	init := &rule{Case: "x", Object: "service web", Field: "init", Reason: "r"}
	tests := []struct {
		name       string
		got        *side
		rules      rules
		status     status
		unexpected bool
	}{
		{"equal", sideWith(fields{"init": true, "user": "1"}, works), rules{}, pass, false},
		{"new gap", sideWith(fields{"user": "1"}, works), rules{}, fail, true},
		{"known gap still fails", sideWith(fields{"user": "1"}, works), rules{known: []*rule{init}}, fail, false},
		{"intended", sideWith(fields{"user": "1"}, works), rules{intended: []*rule{init}}, pass, false},
		{"rule covers one field only", sideWith(fields{"user": "2"}, works), rules{intended: []*rule{init}}, fail, true},
		{"known gap is gone", ref, rules{known: []*rule{init}}, pass, true},
		{"additional setting", sideWith(fields{"init": true, "user": "1", "tty": true}, works), rules{}, fail, true},
		{"failed probe", sideWith(fields{"init": true, "user": "1"}, map[string]probeResult{"p": {Detail: "no answer"}}), rules{}, fail, true},
		{"missing probe result", sideWith(fields{"init": true, "user": "1"}, nil), rules{}, fail, true},
		{"failed deploy", &side{failure: "deploy: 422"}, rules{}, fail, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &caseResult{Name: "x", compared: true}
			r.Diffs, r.Fields = compareSides(c, ref, tt.got)
			r.judge(&tt.rules)
			if r.Status != tt.status || r.unexpected() != tt.unexpected {
				t.Errorf("status %s, unexpected %v; want %s, %v", r.Status, r.unexpected(), tt.status, tt.unexpected)
			}
		})
	}
}

// A case that was not compared is never good, whatever its status.
func TestReportNeedsEvidence(t *testing.T) {
	good := func() *caseResult { return &caseResult{Name: "a", Status: pass, compared: true} }
	tests := []struct {
		name  string
		cases []*caseResult
		ok    bool
	}{
		{"compared", []*caseResult{good()}, true},
		{"no cases", nil, false},
		{"skipped", []*caseResult{good(), skipped(&testCase{Name: "b"}, "time limit")}, false},
		{"inconclusive", []*caseResult{good(), {Name: "b", Status: inconclusive}}, false},
		{"docker compose failed", []*caseResult{{Name: "b", Status: fail}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &report{Cases: tt.cases}
			r.finish()
			if r.OK != tt.ok {
				t.Errorf("ok = %v, want %v", r.OK, tt.ok)
			}
		})
	}
}

func TestAnnounced(t *testing.T) {
	ws := []warning{{Service: "web", Key: "init"}, {Service: "web", Key: "deploy.resources.limits.memory"},
		{Service: "web", Key: "volumes.volume.subpath"}, {Service: "web", Key: "blkio_config"}, {Key: "networks.back.ipam"}}
	tests := []struct {
		object, field string
		want          bool
	}{
		{"service web", "init", true},
		{"service db", "init", false},
		{"service web", "mem_limit", true},
		{"service web", "volumes[/data].subpath", true},
		{"service web", "blkio_config.weight", true},
		{"service web", "volumes[/data].nocopy", false},
		{"service web", "volumes[/data]", false},
		{"network back", "ipam[10.0.0.0/24]", true},
		{"network front", "ipam[10.0.0.0/24]", false},
		{"case", "deploy", false},
		{"case", "behaviour[x]", false},
	}
	for _, tt := range tests {
		if got := announced(ws, tt.object, tt.field); got != tt.want {
			t.Errorf("announced(%s, %s) = %v", tt.object, tt.field, got)
		}
	}
}

// A server that doesn't answer says nothing about its deploys.
func TestUnreachableIsNotAnAnswer(t *testing.T) {
	answers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"no"}`, http.StatusUnprocessableEntity)
	}))
	defer answers.Close()
	untrusted := httptest.NewTLSServer(answers.Config.Handler)
	defer untrusted.Close()
	for url, want := range map[string]bool{answers.URL: false, untrusted.URL: true, "http://127.0.0.1:1": true} {
		d := &dockmesh{url: url}
		err := d.request(t.Context(), http.MethodGet, "/stacks", nil, nil, nil)
		if err == nil || errors.Is(err, errUnreachable) != want {
			t.Errorf("%s: %v", url, err)
		}
	}
}
