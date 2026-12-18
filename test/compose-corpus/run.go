package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// side is the result of deploying a case one way.
type side struct {
	obs      *observation
	probes   map[string]probeResult
	warnings []warning
	// took is how long the slowest probe waited for its answer.
	took time.Duration
	// failure is why the case could not be deployed or did not get ready.
	failure string
	// refused: the deploy itself returned that failure to the user.
	refused bool
	// unreachable: the API gave no answer, so there is no result.
	unreachable bool
}

type probeResult struct {
	OK     bool
	Detail string
}

// caseResult is the comparison of one case.
type caseResult struct {
	Name    string `json:"case"`
	About   string `json:"about"`
	Status  status `json:"status"`
	Seconds int    `json:"seconds"`
	// Reason says why a case is SKIPPED or INCONCLUSIVE, or what could
	// not be deployed.
	Reason   string       `json:"reason,omitempty"`
	Diffs    []*diff      `json:"differences,omitempty"`
	Stale    []string     `json:"stale_rules,omitempty"`
	Fields   []fieldCount `json:"fields,omitempty"`
	Probes   int          `json:"probes"`
	Warnings []warning    `json:"dockmesh_warnings,omitempty"`
	// PullRetries are the transient pull failures that led to a repeated pull.
	PullRetries []string `json:"pull_retries,omitempty"`

	compared bool
}

type status string

const interrupted = "the run was interrupted"

const (
	pass         status = "PASS"
	fail         status = "FAIL"
	inconclusive status = "INCONCLUSIVE"
	skip         status = "SKIPPED"
)

func skipped(c *testCase, why string) *caseResult {
	return &caseResult{Name: c.Name, About: c.About, Status: skip, Reason: why}
}

func runCase(ctx context.Context, c *testCase, dc *dockerCompose, dm *dockmesh) *caseResult {
	start := time.Now()
	r := &caseResult{Name: c.Name, About: c.About, Probes: len(c.Probes)}
	defer func() { r.Seconds = int(time.Since(start).Seconds()) }()
	if len(c.files) > 0 && dm.stacksRoot == "" {
		r.Status, r.Reason = skip, "the case has files next to compose.yaml; set -stacks-root"
		return r
	}
	// Clean up even when the run is interrupted.
	cleanCtx := context.WithoutCancel(ctx)
	if err := dc.prepare(c); err != nil {
		r.Status, r.Reason = inconclusive, err.Error()
		return r
	}
	defer removeTree(cleanCtx, dc.dir(c))
	dc.remove(cleanCtx, c)
	dm.remove(cleanCtx, c)
	defer func() { _ = external(cleanCtx, c, "rm") }()
	if err := external(ctx, c, "create"); err != nil {
		r.Status, r.Reason = inconclusive, err.Error()
		return r
	}

	resolved, err := dc.resolved(ctx, c)
	if err != nil {
		r.Status, r.Reason = fail, "docker compose can't read the file: "+err.Error()
		return r
	}
	retried, err := dc.pull(ctx, c)
	r.PullRetries = retried
	if err != nil {
		r.Status, r.Reason = inconclusive, fmt.Sprintf("the images can't be pulled (%d attempts): %v", len(retried)+1, err)
		return r
	}
	ref := deploySide(ctx, c, dc, resolved, c.Timeout)
	dc.remove(cleanCtx, c)
	if ctx.Err() != nil {
		r.Status, r.Reason = skip, interrupted
		return r
	}
	if ref.failure != "" {
		r.Status, r.Reason = fail, "docker compose: "+ref.failure
		return r
	}
	for _, p := range c.Probes {
		if res := ref.probes[p.Name]; !res.OK {
			r.Status, r.Reason = inconclusive, fmt.Sprintf("probe %q does not hold after docker compose either: %s", p.Name, res.Detail)
			return r
		}
	}

	// A probe that docker compose answered quickly won't succeed after a
	// long wait either.
	got := deploySide(ctx, c, dm, resolved, min(c.Timeout, 3*ref.took+5*time.Second))
	dm.remove(cleanCtx, c)
	if ctx.Err() != nil {
		r.Status, r.Reason = skip, interrupted
		return r
	}
	if got.unreachable {
		r.Status, r.Reason = inconclusive, got.failure
		return r
	}
	r.compared = true
	r.Warnings = got.warnings
	if got.failure != "" {
		r.Reason = "Dockmesh: " + got.failure
	}
	r.Diffs, r.Fields = compareSides(c, ref, got)
	return r
}

// external creates or removes the networks and volumes a case expects.
func external(ctx context.Context, c *testCase, verb string) error {
	for kind, names := range map[string][]string{"network": c.Networks, "volume": c.Volumes} {
		for _, name := range names {
			if verb == "create" {
				_, _ = docker(ctx, kind, "rm", name)
			}
			if _, err := docker(ctx, kind, verb, name); err != nil {
				return fmt.Errorf("%s %s %s: %w", verb, kind, name, err)
			}
		}
	}
	return nil
}

func deploySide(ctx context.Context, c *testCase, d deployer, resolved *resolvedProject, probeTimeout time.Duration) *side {
	s := &side{probes: map[string]probeResult{}}
	ev := watchEvents(ctx, d.project(c))
	defer ev.stop()
	var err error
	if s.warnings, err = d.deploy(ctx, c); err != nil {
		s.failure = "deploy: " + err.Error()
		s.unreachable = errors.Is(err, errUnreachable)
		s.refused = !s.unreachable
		return s
	}
	containers, err := waitReady(ctx, d.project(c), c.Timeout)
	if err != nil {
		s.failure = err.Error()
		return s
	}
	networks, err := inspectProject(ctx, "network", d.project(c))
	if err != nil {
		s.failure = err.Error()
		return s
	}
	volumes, err := inspectProject(ctx, "volume", d.project(c))
	if err != nil {
		s.failure = err.Error()
		return s
	}
	n := &normaliser{project: d.project(c), dir: d.dir(c), resolved: resolved}
	s.obs = n.observe(containers, networks, volumes)
	ev.startOrder(s.obs, resolved)
	for _, p := range c.Probes {
		start := time.Now()
		s.probes[p.Name] = p.run(ctx, d.project(c), probeTimeout)
		s.took = max(s.took, time.Since(start))
	}
	return s
}

// waitReady waits until every container is healthy, running without a
// healthcheck, or finished.
func waitReady(ctx context.Context, project string, timeout time.Duration) ([]map[string]any, error) {
	deadline := time.Now().Add(timeout)
	for {
		cs, err := inspectProject(ctx, "container", project)
		if err != nil {
			return nil, err
		}
		if len(cs) == 0 {
			return nil, errors.New("no containers after the deploy")
		}
		var waiting []string
		for _, c := range cs {
			switch st := state(c); {
			case st == "running", st == "running, healthy", strings.HasPrefix(st, "exited"):
			default:
				waiting = append(waiting, strings.TrimPrefix(str(c["Name"]), "/")+" is "+st)
			}
		}
		if len(waiting) == 0 {
			return cs, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("not ready after %s: %s", timeout, strings.Join(waiting, ", "))
		}
		if err := pause(ctx); err != nil {
			return nil, err
		}
	}
}

func pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(pollInterval):
		return nil
	}
}

func (p *probe) run(ctx context.Context, project string, timeout time.Duration) probeResult {
	deadline := time.Now().Add(timeout)
	for {
		detail, ok := p.try(ctx, project)
		if ok {
			return probeResult{OK: true}
		}
		if time.Now().After(deadline) || pause(ctx) != nil {
			return probeResult{Detail: tail(detail, 300)}
		}
	}
}

func (p *probe) try(ctx context.Context, project string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if p.HTTP != "" {
		return p.request(ctx)
	}
	out, err := docker(ctx, "ps", "-aq", "--filter", "label=com.docker.compose.project="+project,
		"--filter", "label=com.docker.compose.service="+p.Service)
	ids := strings.Fields(out)
	if err != nil || len(ids) == 0 {
		return fmt.Sprintf("service %s has no container (%v)", p.Service, err), false
	}
	args := append([]string{"exec", ids[0]}, p.Exec...)
	if p.Logs {
		args = []string{"logs", ids[0]}
	}
	b, err := command(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		return fmt.Sprintf("%v: %s", err, b), false
	}
	return string(b), p.re.Match(b)
}

var probeClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (p *probe) request(ctx context.Context) (string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.HTTP, nil)
	if err != nil {
		return err.Error(), false
	}
	res, err := probeClient.Do(req)
	if err != nil {
		return err.Error(), false
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err.Error(), false
	}
	ok := (p.Status == 0 || p.Status == res.StatusCode) && p.re.Match(b)
	return fmt.Sprintf("%d %s", res.StatusCode, b), ok
}

// events records when the containers of a project started, became healthy
// and finished.
type events struct {
	mu     sync.Mutex
	first  map[string]map[string]int64
	cancel context.CancelFunc
	done   chan struct{}
}

func watchEvents(ctx context.Context, project string) *events {
	ctx, cancel := context.WithCancel(ctx)
	e := &events{first: map[string]map[string]int64{}, cancel: cancel, done: make(chan struct{})}
	cmd := command(ctx, "docker", "events", "--since", fmt.Sprint(time.Now().Unix()), "--format", "{{json .}}",
		"--filter", "type=container", "--filter", "event=start", "--filter", "event=die", "--filter", "event=health_status",
		"--filter", "label=com.docker.compose.project="+project)
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "docker events:", err)
		close(e.done)
		return e
	}
	go func() {
		defer close(e.done)
		sc := bufio.NewScanner(out)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			var ev struct {
				Action   string
				TimeNano int64 `json:"timeNano"`
				Actor    struct{ Attributes map[string]string }
			}
			if json.Unmarshal(sc.Bytes(), &ev) == nil {
				e.add(ev.Actor.Attributes["com.docker.compose.service"], ev.Action, ev.Actor.Attributes["exitCode"], ev.TimeNano)
			}
		}
		_ = cmd.Wait()
	}()
	return e
}

func (e *events) add(service, action, exitCode string, t int64) {
	switch action {
	case "start":
	case "health_status: healthy":
		action = "healthy"
	case "die":
		if exitCode != "0" {
			return
		}
		action = "completed"
	default:
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.first[service] == nil {
		e.first[service] = map[string]int64{}
	}
	if _, seen := e.first[service][action]; !seen {
		e.first[service][action] = t
	}
}

func (e *events) stop() {
	e.cancel()
	<-e.done
}

var conditions = map[string]string{
	"service_started":                "start",
	"service_healthy":                "healthy",
	"service_completed_successfully": "completed",
}

// startOrder adds a start_order entry per dependency: whether the service
// started only once the condition was met.
func (e *events) startOrder(o *observation, resolved *resolvedProject) {
	// The events of the last start may still be on their way.
	time.Sleep(pollInterval)
	e.mu.Lock()
	defer e.mu.Unlock()
	for name, svc := range resolved.Services {
		f := o.objects["service "+name]
		if f == nil {
			continue
		}
		for dep, d := range svc.DependsOn {
			started, met := e.first[name]["start"], e.first[dep][conditions[d.Condition]]
			v := "waited for " + d.Condition
			switch {
			case started == 0:
				v = "never started"
			case met == 0 || met >= started:
				v = "did not wait for " + d.Condition
			}
			f["start_order["+dep+"]"] = v
		}
	}
}
