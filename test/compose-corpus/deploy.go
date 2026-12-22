package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// deployer is one of the two ways a case gets deployed.
type deployer interface {
	// project is the compose project name of the case.
	project(c *testCase) string
	// dir is the project directory on the Docker host.
	dir(c *testCase) string
	deploy(ctx context.Context, c *testCase) ([]warning, error)
	remove(ctx context.Context, c *testCase)
}

// warning is a compose key Dockmesh said it left out.
type warning struct {
	Service string `json:"service"`
	Key     string `json:"key"`
	Message string `json:"message"`
}

const composePrefix = "corpus-cc-"

var stackPrefix = regexp.MustCompile(`^corpus-[a-z0-9]+-$`)

type dockerCompose struct {
	bin  string
	work string
}

func (d *dockerCompose) project(c *testCase) string { return composePrefix + c.Name }
func (d *dockerCompose) dir(c *testCase) string     { return filepath.Join(d.work, d.project(c)) }

func (d *dockerCompose) run(ctx context.Context, c *testCase, args ...string) (string, error) {
	cmd := command(ctx, d.bin, append([]string{"-p", d.project(c)}, args...)...)
	cmd.Dir = d.dir(c)
	return output(cmd)
}

func (d *dockerCompose) prepare(c *testCase) error {
	dir := d.dir(c)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, composeFile), []byte(c.compose), 0o600); err != nil {
		return err
	}
	if c.env != "" {
		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(c.env), 0o600); err != nil {
			return err
		}
	}
	return c.writeFiles(dir)
}

func (d *dockerCompose) deploy(ctx context.Context, c *testCase) ([]warning, error) {
	_, err := d.run(ctx, c, "up", "-d", "--quiet-pull")
	return nil, err
}

func (d *dockerCompose) remove(ctx context.Context, c *testCase) {
	dropContainers(ctx, d.project(c))
	_, _ = d.run(ctx, c, "down", "-v", "--remove-orphans", "--rmi", "local", "-t", "1")
	sweepProject(ctx, d.project(c))
}

// pullWaits are the pauses before each repeated pull. A registry or the
// mirror in front of it can cut transfers off for minutes, not seconds.
var pullWaits = []time.Duration{15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute}

// pull gets the missing images. Transient failures are retried and each one
// is returned, so the report shows that the case needed them; any other
// failure ends it at once.
func (d *dockerCompose) pull(ctx context.Context, c *testCase) (retried []string, err error) {
	for i := 0; ; i++ {
		if _, err = d.run(ctx, c, "pull", "--quiet", "--policy", "missing", "--ignore-buildable"); err == nil || ctx.Err() != nil {
			return retried, err
		}
		if i == len(pullWaits) || !transientPull(err) {
			return retried, err
		}
		retried = append(retried, lastLine(err.Error()))
		select {
		case <-ctx.Done():
			return retried, ctx.Err()
		case <-time.After(pullWaits[i]):
		}
	}
}

// transientPull reports whether a failed pull may work when repeated: a
// transfer cut off, a timeout, a rate limit or a server error. A missing
// image or refused credentials stay as they are.
func transientPull(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"manifest unknown", "not found", "denied", "unauthorized"} {
		if strings.Contains(msg, s) {
			return false
		}
	}
	for _, s := range []string{"unexpected eof", "short read", "connection reset", "connection refused", "broken pipe",
		"timeout", "toomanyrequests", "429 too many requests", "retry-after", "500 internal server error",
		"502 bad gateway", "503 service unavailable", "504 gateway timeout"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 200 {
		s = strings.ToValidUTF8(s[:200], "")
	}
	return s
}

// resolved is the project as docker compose reads it.
func (d *dockerCompose) resolved(ctx context.Context, c *testCase) (*resolvedProject, error) {
	out, err := d.run(ctx, c, "config", "--format", "json")
	if err != nil {
		return nil, err
	}
	p := &resolvedProject{}
	return p, json.Unmarshal([]byte(out), p)
}

// dockmesh deploys through the API, as the UI does.
type dockmesh struct {
	url        string
	token      string
	host       string
	stacksRoot string
	stackDirs  string
	prefix     string
	// client trusts only the server's certificate when one is given.
	client http.Client
}

// errUnreachable: no HTTP answer, so nothing is known about the deploy.
var errUnreachable = errors.New("the Dockmesh API did not answer")

func (d *dockmesh) trust(certFile string) error {
	b, err := os.ReadFile(certFile)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(b) {
		return fmt.Errorf("%s: no PEM certificate", certFile)
	}
	d.client.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	return nil
}

func (d *dockmesh) project(c *testCase) string { return d.prefix + c.Name }
func (d *dockmesh) dir(c *testCase) string     { return filepath.Join(d.stackDirs, d.project(c)) }

// apiError is an answer of Dockmesh other than a success.
type apiError struct {
	status       int
	where        string
	Message      string `json:"error"`
	Code         string `json:"code"`
	ConfirmToken string `json:"confirm_token"`
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s: %d: %s", e.where, e.status, e.Message)
}

func (d *dockmesh) request(ctx context.Context, method, path string, query url.Values, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	u := d.url + "/api/v1" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if d.token != "" {
		req.Header.Set("Authorization", "Bearer "+d.token)
	}
	res, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", errUnreachable, err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("%w: %w", errUnreachable, err)
	}
	if res.StatusCode >= 300 {
		e := &apiError{status: res.StatusCode, where: method + " " + path}
		if json.Unmarshal(b, e) != nil || e.Message == "" {
			e.Message = tail(string(b), 600)
		}
		return e
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

func (d *dockmesh) version(ctx context.Context) string {
	var v struct {
		Version string `json:"version"`
	}
	if err := d.request(ctx, http.MethodGet, "/health", nil, nil, &v); err != nil || v.Version == "" {
		return "unknown"
	}
	return v.Version
}

func (d *dockmesh) deploy(ctx context.Context, c *testCase) ([]warning, error) {
	name := d.project(c)
	in := map[string]string{"name": name, "compose": c.compose, "env": c.env, "host_id": d.host}
	if err := d.request(ctx, http.MethodPost, "/stacks", nil, in, nil); err != nil {
		return nil, err
	}
	if err := c.writeFiles(filepath.Join(d.stacksRoot, name)); err != nil {
		return nil, err
	}
	var out struct {
		Warnings []warning `json:"compose_warnings"`
	}
	// The case's files were written next to compose.yaml outside Dockmesh;
	// confirming the listed ones is what a user does after reviewing them.
	query := url.Values{"host": {d.host}}
	err := d.request(ctx, http.MethodPost, "/stacks/"+name+"/deploy", query, nil, &out)
	var conflict *apiError
	if errors.As(err, &conflict) && conflict.Code == "modified_outside" && conflict.ConfirmToken != "" {
		query.Set("confirm_external", conflict.ConfirmToken)
		err = d.request(ctx, http.MethodPost, "/stacks/"+name+"/deploy", query, nil, &out)
	}
	return out.Warnings, err
}

func (d *dockmesh) remove(ctx context.Context, c *testCase) {
	name := d.project(c)
	dropContainers(ctx, name)
	_ = d.request(ctx, http.MethodDelete, "/stacks/"+name, url.Values{"stop": {"true"}, "networks": {"true"}, "volumes": {"true"}}, nil, nil)
	sweepProject(ctx, name)
	if d.stacksRoot != "" {
		removeTree(ctx, filepath.Join(d.stacksRoot, name))
	}
}

// resolvedProject is the part of `docker compose config` the comparison
// needs to know what the file asks for.
type resolvedProject struct {
	Name     string                     `json:"name"`
	Services map[string]resolvedService `json:"services"`
	Networks map[string]struct {
		Name string `json:"name"`
		IPAM struct {
			Config []struct {
				Subnet string `json:"subnet"`
			} `json:"config"`
		} `json:"ipam"`
	} `json:"networks"`
}

type resolvedService struct {
	DependsOn map[string]struct {
		Condition string `json:"condition"`
	} `json:"depends_on"`
	Configs  []fileRef `json:"configs"`
	Secrets  []fileRef `json:"secrets"`
	Networks map[string]struct {
		MacAddress string `json:"mac_address"`
	} `json:"networks"`
}

type fileRef struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

const pollInterval = 500 * time.Millisecond
