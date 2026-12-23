package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testID = "5a0454cc4c18aaaabbbbccccddddeeeeffff0000111122223333444455556666"

func parse(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	return m
}

// testContainer is an inspect answer of project with extra JSON members in
// Config and HostConfig.
func testContainer(t *testing.T, project, config, host string) map[string]any {
	t.Helper()
	return parse(t, `{"Id":"`+testID+`","Name":"/`+project+`-web-1","Image":"sha256:1",
		"State":{"Status":"running"},
		"Config":{"Labels":{"com.docker.compose.service":"web","com.docker.compose.project":"`+project+`"}`+config+`},
		"HostConfig":{"NetworkMode":"bridge"`+host+`},
		"NetworkSettings":{"Networks":{"`+project+`_default":{"Aliases":["`+project+`-web-1","web"]}}}}`)
}

func observeOne(t *testing.T, project, config, host string) fields {
	t.Helper()
	n := &normaliser{project: project, dir: "/work/" + project, resolved: &resolvedProject{Name: "cc-x"}}
	return n.observe([]map[string]any{testContainer(t, project, config, host)}, nil, nil).objects["service web"]
}

func TestNormaliseHidesOnlyTheProject(t *testing.T) {
	tests := []struct {
		name         string
		config, host string
	}{
		{"names and directory", `,"Env":["A=PROJECT","B=/work/PROJECT/x"]`, `,"Binds":["/work/PROJECT/x:/x"]`},
		{"generated host name", `,"Hostname":"5a0454cc4c18"`, ``},
		{"PID namespace of a container", ``, `,"PidMode":"container:` + testID + `"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, p := range []string{"cc-x", "dm-x"} {
				r := strings.NewReplacer("PROJECT", p)
				got = append(got, encode(observeOne(t, p, r.Replace(tt.config), r.Replace(tt.host))))
			}
			if got[0] != got[1] {
				t.Errorf("\n%s\n%s", got[0], got[1])
			}
		})
	}
}

func TestObserveKeepsSettings(t *testing.T) {
	tests := []struct {
		name         string
		config, host string
		field, want  string
	}{
		{"unknown option", ``, `,"NewInDocker99":{"A":1}`, "HostConfig.NewInDocker99", `{"A":1}`},
		{"zero that means something", ``, `,"MemorySwappiness":0`, "mem_swappiness", `0`},
		{"zero stop timeout", `,"StopTimeout":0`, ``, "stop_grace_period", `0`},
		{"zero limit", ``, `,"Memory":0`, "mem_limit", absent},
		{"proxy password", `,"Env":["HTTP_PROXY=http://u:p@proxy"]`, ``, "environment[HTTP_PROXY]", `"<hidden>"`},
		{"empty variable", `,"Env":["A="]`, ``, "environment[A]", `""`},
		{"removed variable", `,"Env":["A"]`, ``, "environment[A]", absent},
		{"own label", ``, ``, "labels[com.docker.compose.project]", absent},
		{"host name", `,"Hostname":"web.example"`, ``, "hostname", `"web.example"`},
		{"host UTS namespace", ``, `,"UTSMode":"host"`, "uts", `"host"`},
		{"tmpfs", ``, `,"Tmpfs":{"/run":""}`, "tmpfs[/run]", `""`},
		{"volume option", ``, `,"Mounts":[{"Type":"volume","Target":"/d","VolumeOptions":{"NoCopy":true}}]`, "volumes[/d].nocopy", `true`},
		{"list order", ``, `,"CapAdd":["B","A"]`, "cap_add", `["A","B"]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := show(observeOne(t, "cc-x", tt.config, tt.host), tt.field); got != tt.want {
				t.Errorf("%s = %s, want %s", tt.field, got, tt.want)
			}
		})
	}
}

func TestAliasThatStartsTheContainerID(t *testing.T) {
	const id = "db0454cc4c18aaaabbbbccccddddeeeeffff0000111122223333444455556666"
	c := parse(t, `{"Id":"`+id+`","Name":"/x-db-1","NetworkSettings":{"Networks":{"x_default":{"Aliases":["x-db-1","db","db0454cc4c18"]}}}}`)
	f := fields{}
	(&normaliser{project: "x"}).endpoints(f, "db", c)
	if got := encode(f["networks[default].aliases"]); got != `["db"]` {
		t.Errorf("aliases = %s, want only the service name", got)
	}
}

func TestSharedNamespaceHostName(t *testing.T) {
	owner := parse(t, `{"Id":"`+testID+`","Config":{"Labels":{"com.docker.compose.service":"gateway"}}}`)
	app := parse(t, `{"Id":"ffff","Config":{"Hostname":"5a0454cc4c18","Labels":{"com.docker.compose.service":"app"}},
		"HostConfig":{"NetworkMode":"container:`+testID+`"}}`)
	n := &normaliser{project: "cc-x"}
	f := n.observe([]map[string]any{owner, app}, nil, nil).objects["service app"]
	if _, ok := f["hostname"]; ok {
		t.Error("the generated host name of the owner counts as a setting")
	}
	if f["network_mode"] != "container:<gateway>" {
		t.Errorf("network_mode = %v", f["network_mode"])
	}
}

func TestTextReplacesLongerIDFirst(t *testing.T) {
	short := parse(t, `{"Id":"ffff","Config":{"Labels":{"com.docker.compose.service":"app"}}}`)
	long := parse(t, `{"Id":"`+testID+`","Config":{"Labels":{"com.docker.compose.service":"gateway"}}}`)
	// Map iteration order differs between runs, so one pass could pass by luck.
	for range 100 {
		n := &normaliser{project: "cc-x"}
		n.observe([]map[string]any{short, long}, nil, nil)
		if got := n.text("container:" + testID + " ffff"); got != "container:<gateway> <app>" {
			t.Fatalf("text = %q", got)
		}
	}
}

func TestIpamComparesOnlyNamedSubnets(t *testing.T) {
	resolved := &resolvedProject{}
	if err := json.Unmarshal([]byte(`{"name":"cc-x","networks":{"six":{"name":"cc-x_six","ipam":{"config":[{"subnet":"fd00::/64"}]}}}}`), resolved); err != nil {
		t.Fatal(err)
	}
	n := &normaliser{project: "dm-x", resolved: resolved}
	f := n.network(parse(t, `{"Name":"dm-x_six","Driver":"bridge","IPAM":{"Config":[{"Subnet":"fd00::/64"},{"Subnet":"172.19.0.0/16"}]}}`))
	if show(f, "ipam[fd00::/64]") == absent {
		t.Error("the configured subnet is missing")
	}
	if show(f, "ipam[172.19.0.0/16]") != absent {
		t.Error("the subnet Docker picked is compared")
	}
}

func TestStartOrder(t *testing.T) {
	resolved := &resolvedProject{}
	if err := json.Unmarshal([]byte(`{"services":{"app":{"depends_on":{"db":{"condition":"service_healthy"}}}}}`), resolved); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		events [][2]string
		want   string
	}{
		{"waited", [][2]string{{"db", "start"}, {"db", "health_status: healthy"}, {"app", "start"}}, "waited for service_healthy"},
		{"too early", [][2]string{{"db", "start"}, {"app", "start"}, {"db", "health_status: healthy"}}, "did not wait for service_healthy"},
		{"never healthy", [][2]string{{"db", "start"}, {"db", "health_status: unhealthy"}, {"app", "start"}}, "did not wait for service_healthy"},
		{"not started", [][2]string{{"db", "start"}, {"db", "health_status: healthy"}}, "never started"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &events{first: map[string]map[string]int64{}}
			for i, ev := range tt.events {
				e.add(ev[0], ev[1], "", int64(i+1))
			}
			o := &observation{objects: map[string]fields{"service app": {}}}
			e.startOrder(o, resolved)
			if got := o.objects["service app"]["start_order[db]"]; got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCasesAndRulesLoad(t *testing.T) {
	names := map[string]bool{}
	ports := map[string]string{}
	for _, set := range []string{"fixtures", "realworld"} {
		cases, err := loadCases(set, "", false)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cases {
			if names[c.Name] {
				t.Errorf("case %s exists in both sets", c.Name)
			}
			names[c.Name] = true
			for _, line := range strings.Split(c.compose, "\n") {
				image, ok := strings.CutPrefix(strings.TrimSpace(line), "image: ")
				if ok && !strings.Contains(image, "@sha256:") {
					t.Errorf("%s: image %s is not pinned by digest", c.Name, image)
				}
			}
			for _, p := range c.Probes {
				if _, rest, ok := strings.Cut(p.HTTP, "://"); ok {
					host, _, _ := strings.Cut(rest, "/")
					if other := ports[host]; other != "" && other != c.Name {
						t.Errorf("%s and %s both use %s and can't run at the same time", other, c.Name, host)
					}
					ports[host] = c.Name
				}
			}
		}
	}
	for _, known := range knownFiles {
		rs, err := loadRules(".", known)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range append(rs.intended, rs.known...) {
			if !names[r.Case] {
				t.Errorf("%s: rule for a case that doesn't exist: %s", known, r)
			}
		}
	}
}

func TestLoadRulesRefuses(t *testing.T) {
	tests := []struct{ name, file, rule string }{
		{"wildcard", "known-gaps.yaml", `{case: a, object: service web, field: "*"}`},
		{"no field", "known-gaps.yaml", `{case: a, object: service web}`},
		{"unknown key", "known-gaps.yaml", `{case: a, object: b, field: c, value: d}`},
		{"no reason", "intended-differences.yaml", `{case: a, object: b, field: c}`},
		{"failed deploy", "intended-differences.yaml", `{case: a, object: case, field: deploy, reason: r}`},
		{"failed probe", "intended-differences.yaml", `{case: a, object: case, field: "behaviour[x]", reason: r}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range []string{"known-gaps.yaml", "intended-differences.yaml"} {
				content := ""
				if f == tt.file {
					content = "- " + tt.rule + "\n"
				}
				if err := os.WriteFile(filepath.Join(dir, f), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := loadRules(dir, knownFiles["classic"]); err == nil {
				t.Error("accepted")
			}
		})
	}
}
