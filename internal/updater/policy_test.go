package updater

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/imagecheck"
)

func TestParseMinAgeDays(t *testing.T) {
	tests := []struct {
		in   string
		want int
		ok   bool
	}{
		{"0", 0, true}, {"3", 3, true}, {"3d", 3, true}, {" 7 ", 7, true}, {"365", 365, true},
		{"366", 0, false}, {"-1", 0, false}, {"", 0, false}, {"3h", 0, false}, {"1.5", 0, false},
	}
	for _, tt := range tests {
		got, ok := ParseMinAgeDays(tt.in)
		if got != tt.want || ok != tt.ok {
			t.Errorf("ParseMinAgeDays(%q) = %d, %v; want %d, %v", tt.in, got, ok, tt.want, tt.ok)
		}
	}
}

func TestPolicyFromLabels(t *testing.T) {
	tests := []struct {
		name    string
		labels  map[string]string
		minAge  int
		level   string
		invalid []string
	}{
		{"none", nil, -1, "", nil},
		{"min age", map[string]string{LabelMinAge: "5"}, 5, "", nil},
		{"bad min age", map[string]string{LabelMinAge: "soon"}, -1, "", []string{LabelMinAge}},
		{"semver", map[string]string{LabelSemver: "Minor"}, -1, "minor", nil},
		{"bad level", map[string]string{LabelSemver: "latest"}, -1, "", []string{LabelSemver}},
		{"bad pattern", map[string]string{LabelSemver: "major", LabelSemverInclude: "("}, -1, "", []string{LabelSemverInclude}},
	}
	for _, tt := range tests {
		p := policyFromLabels(tt.labels)
		level := ""
		if p.semver != nil {
			level = p.semver.level
		}
		if p.minAge != tt.minAge || level != tt.level || !slices.Equal(p.invalid, tt.invalid) {
			t.Errorf("%s: got minAge %d, level %q, invalid %v", tt.name, p.minAge, level, p.invalid)
		}
	}
}

func TestPolicyMergeKeepsShortestWait(t *testing.T) {
	tests := []struct {
		name   string
		labels []map[string]string
		global int
		want   int
	}{
		{"labels only", []map[string]string{{LabelMinAge: "7"}, {LabelMinAge: "2"}}, 5, 2},
		{"label longer than global", []map[string]string{{LabelMinAge: "7"}, nil}, 3, 3},
		{"label shorter than global", []map[string]string{nil, {LabelMinAge: "0"}}, 3, 0},
		{"no label", []map[string]string{nil, nil}, 3, -1},
	}
	for _, tt := range tests {
		p := policyFromLabels(tt.labels[0])
		for _, l := range tt.labels[1:] {
			p.merge(policyFromLabels(l))
		}
		p.resolve(tt.global)
		if p.minAge != tt.want {
			t.Errorf("%s: minAge %d, want %d", tt.name, p.minAge, tt.want)
		}
	}
	p := policyFromLabels(nil)
	p.merge(policyFromLabels(map[string]string{LabelSemver: "patch"}))
	if p.semver == nil || p.semver.level != "patch" {
		t.Errorf("semver rules not taken from the opted-in container: %+v", p)
	}
}

func TestNewerTag(t *testing.T) {
	tags := []string{"1.27.3", "1.27.4", "1.28.0", "1.28.1-rc1", "2.0.0", "1.27.5-alpine", "1.29.0-alpine",
		"latest", "v1.30.0", "1.27", "1.28", "16", "17", "17-alpine", "1.27.10"}
	tests := []struct {
		current, level, include, exclude, want string
	}{
		{"1.27.3", "patch", "", "", "1.27.10"},
		{"1.27.3", "minor", "", "", "1.28.0"},
		{"1.27.3", "major", "", "", "2.0.0"},
		{"1.27.3", "major", `^1\.`, "", "1.28.0"},
		{"1.27.3", "minor", "", `^1\.28`, "1.27.10"},
		{"1.27.3-alpine", "minor", "", "", "1.29.0-alpine"},
		{"1.27", "minor", "", "", "1.28"},
		{"1.27", "patch", "", "", ""},
		{"16", "major", "", "", "17"},
		{"16", "minor", "", "", ""},
		{"2.0.0", "major", "", "", ""},
		{"latest", "major", "", "", ""},
		{"v1.29.0", "major", "", "", "v1.30.0"},
	}
	for _, tt := range tests {
		labels := map[string]string{LabelSemver: tt.level, LabelSemverInclude: tt.include, LabelSemverExclude: tt.exclude}
		p := policyFromLabels(labels)
		if got := newerTag(tt.current, tags, p.semver); got != tt.want {
			t.Errorf("newerTag(%s, %s, %q, %q) = %q, want %q", tt.current, tt.level, tt.include, tt.exclude, got, tt.want)
		}
	}
}

func TestSplitTag(t *testing.T) {
	tests := []struct{ in, repo, tag string }{
		{"nginx:1.27", "nginx", "1.27"},
		{"localhost:5000/app:2", "localhost:5000/app", "2"},
		{"localhost:5000/app", "localhost:5000/app", ""},
	}
	for _, tt := range tests {
		if repo, tag := splitTag(tt.in); repo != tt.repo || tag != tt.tag {
			t.Errorf("splitTag(%q) = %q, %q", tt.in, repo, tag)
		}
	}
}

// With a minimum age, a found update waits: the Updates page sees when it
// will be announced, the bell and the flag only come after the wait, and
// a restart in between neither restarts the wait nor skips it.
func TestWatcherMinimumAge(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	hosts := newFakeHosts((&fakeHost{id: "local"}).run("nginx:1", d("old"), nil))
	reg := newFakeRegistry()
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("new")}
	start := time.Now()
	var seen time.Time
	for i := range 2 {
		w := NewWatcher(database, 0)
		w.SetHosts(hosts)
		w.SetRegistry(reg)
		w.SetMinAgeDays(func() int { return 3 })
		n := &fakeNotifier{}
		w.SetNotifier(n)
		w.load(context.Background())
		w.poll(context.Background(), nil)
		info := mustGet(t, w, "local", "nginx:1")
		if info.UpdateAvailable || info.AnnounceAt == nil || info.MinAgeDays != 3 {
			t.Fatalf("start %d: waiting update = %+v", i, info)
		}
		if i == 0 {
			seen = info.AnnounceAt.Add(-3 * 24 * time.Hour)
		} else if got := info.AnnounceAt.Add(-3 * 24 * time.Hour); !got.Equal(seen) {
			t.Fatalf("restart moved first seen from %v to %v", seen, got)
		}
		if seen.Before(start) {
			t.Fatalf("first seen %v before the first check", seen)
		}
		if n.count() != 0 {
			t.Fatalf("start %d: waiting update notified: %+v", i, n.sent)
		}
		w.announceDue(context.Background(), seen.Add(3*24*time.Hour-time.Minute))
		if n.count() != 0 {
			t.Fatal("announced before the minimum age")
		}
	}
	w := NewWatcher(database, 0)
	w.SetMinAgeDays(func() int { return 3 })
	n := &fakeNotifier{}
	w.SetNotifier(n)
	w.load(context.Background())
	w.announceDue(context.Background(), seen.Add(3*24*time.Hour+time.Minute))
	w.announceDue(context.Background(), seen.Add(4*24*time.Hour))
	if n.count() != 1 {
		t.Fatalf("notifications after the wait = %d, want 1", n.count())
	}
}

// A container's label overrides the global minimum age; containers of one
// image that disagree wait for the shortest, so no label hides an update
// from the others.
func TestWatcherMinimumAgeLabel(t *testing.T) {
	hosts := newFakeHosts(
		(&fakeHost{id: "local"}).run("nginx:1", d("old"), map[string]string{LabelMinAge: "0"}),
		(&fakeHost{id: "a1"}).run("nginx:1", d("old"), map[string]string{LabelMinAge: "9"}).
			run("nginx:1", d("old"), map[string]string{LabelMinAge: "2"}),
	)
	reg := newFakeRegistry()
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("new")}
	w, n := newTestWatcher(t, hosts, reg)
	w.SetMinAgeDays(func() int { return 7 })
	w.poll(context.Background(), nil)
	if info := mustGet(t, w, "local", "nginx:1"); !info.UpdateAvailable || info.MinAgeDays != 0 {
		t.Errorf("local with min-age 0 = %+v", info)
	}
	if info := mustGet(t, w, "a1", "nginx:1"); info.UpdateAvailable || info.MinAgeDays != 2 {
		t.Errorf("a1 with min-age 9 and 2 = %+v", info)
	}
	if n.count() != 1 || n.sent[0].AnyOf[0].HostID != "local" || len(n.sent[0].AnyOf) != 1 {
		t.Errorf("notifications = %+v, want one for local only", n.sent)
	}
}

// A host that starts running an image later counts from when the digest
// was first seen on any host, so its wait doesn't start over.
func TestWatcherFirstSeenAcrossHosts(t *testing.T) {
	hosts := newFakeHosts((&fakeHost{id: "local"}).run("nginx:1", d("old"), nil))
	reg := newFakeRegistry()
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("new")}
	w, _ := newTestWatcher(t, hosts, reg)
	w.SetMinAgeDays(func() int { return 3 })
	w.poll(context.Background(), nil)
	first := *mustGet(t, w, "local", "nginx:1").AnnounceAt
	hosts.hosts["a1"] = (&fakeHost{id: "a1"}).run("nginx:1", d("old"), nil)
	time.Sleep(10 * time.Millisecond)
	w.poll(context.Background(), nil)
	if got := *mustGet(t, w, "a1", "nginx:1").AnnounceAt; !got.Equal(first) {
		t.Errorf("a1 announces at %v, want %v like local", got, first)
	}
}

// Results stored before first-seen times were kept were announced at
// once; turning on a minimum age afterwards must not hide them again.
func TestWatcherMinimumAgeKeepsEarlierResults(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if _, err := database.Exec(`INSERT INTO image_update_results
		(target_kind, target_id, image, update_available, local_digest, remote_digest, notified_digest, checked_at)
		VALUES ('host', 'local', 'nginx:1', 1, ?, ?, ?, ?)`, d("old"), d("new"), d("new"), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	hosts := newFakeHosts((&fakeHost{id: "local"}).run("nginx:1", d("old"), nil))
	reg := newFakeRegistry()
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("new")}
	for range 2 {
		w := NewWatcher(database, 0)
		w.SetHosts(hosts)
		w.SetRegistry(reg)
		w.SetMinAgeDays(func() int { return 3 })
		n := &fakeNotifier{}
		w.SetNotifier(n)
		w.load(context.Background())
		w.poll(context.Background(), nil)
		if info := mustGet(t, w, "local", "nginx:1"); !info.UpdateAvailable || info.AnnounceAt != nil {
			t.Fatalf("announced update went back to waiting: %+v", info)
		}
		if n.count() != 0 {
			t.Fatalf("notified again: %+v", n.sent)
		}
	}
	// A newer release after that waits as usual.
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("newer")}
	w := NewWatcher(database, 0)
	w.SetHosts(hosts)
	w.SetRegistry(reg)
	w.SetMinAgeDays(func() int { return 3 })
	w.load(context.Background())
	w.poll(context.Background(), nil)
	if info := mustGet(t, w, "local", "nginx:1"); info.UpdateAvailable || info.AnnounceAt == nil {
		t.Fatalf("newer release = %+v, want waiting", info)
	}
}

// Containers that opt in see the newest tag of their level, announced once
// per tag; one tag list serves every tag of a repository, and a failed
// list keeps the last answer.
func TestWatcherNewerTag(t *testing.T) {
	semver := map[string]string{LabelSemver: "minor"}
	hosts := newFakeHosts(
		(&fakeHost{id: "local"}).run("nginx:1.27.3", d("a"), semver).run("nginx:1.26.0", d("b"), semver).run("redis:7.2.0", d("r"), nil),
	)
	reg := newFakeRegistry()
	reg.tags["nginx:1.27.3"] = imagecheck.Manifest{Digest: d("a")}
	reg.tags["nginx:1.26.0"] = imagecheck.Manifest{Digest: d("b")}
	reg.tags["redis:7.2.0"] = imagecheck.Manifest{Digest: d("r")}
	reg.repoTags["nginx"] = []string{"1.26.0", "1.27.3", "1.28.0", "2.0.0"}
	reg.repoTags["redis"] = []string{"7.2.0", "7.4.0"}
	w, n := newTestWatcher(t, hosts, reg)
	w.poll(context.Background(), nil)
	if got := mustGet(t, w, "local", "nginx:1.27.3"); got.NewerTag != "1.28.0" || got.UpdateAvailable {
		t.Errorf("nginx:1.27.3 = %+v", got)
	}
	if got := mustGet(t, w, "local", "nginx:1.26.0").NewerTag; got != "1.28.0" {
		t.Errorf("nginx:1.26.0 newer tag = %q", got)
	}
	if got := mustGet(t, w, "local", "redis:7.2.0").NewerTag; got != "" {
		t.Errorf("redis without the label shows newer tag %q", got)
	}
	if reg.tagLists != 1 {
		t.Errorf("tag lists = %d, want one for nginx", reg.tagLists)
	}
	if n.count() != 2 {
		t.Fatalf("notifications = %d (%+v), want one per pinned tag", n.count(), n.sent)
	}
	reg.err["nginx"] = imagecheck.ErrRateLimited
	w.poll(context.Background(), nil)
	if got := mustGet(t, w, "local", "nginx:1.27.3").NewerTag; got != "1.28.0" {
		t.Errorf("failed tag list dropped the newer tag: %q", got)
	}
	if n.count() != 2 {
		t.Errorf("notified again: %+v", n.sent)
	}
}

// A newer tag waits for the minimum age like a new digest.
func TestWatcherNewerTagWaits(t *testing.T) {
	hosts := newFakeHosts((&fakeHost{id: "local"}).run("app:1.0.0", d("a"), map[string]string{LabelSemver: "major"}))
	reg := newFakeRegistry()
	reg.tags["app:1.0.0"] = imagecheck.Manifest{Digest: d("a")}
	reg.repoTags["app"] = []string{"1.0.0", "1.1.0"}
	w, n := newTestWatcher(t, hosts, reg)
	w.SetMinAgeDays(func() int { return 2 })
	w.poll(context.Background(), nil)
	info := mustGet(t, w, "local", "app:1.0.0")
	if info.NewerTag != "1.1.0" || info.NewerTagAnnounceAt == nil || n.count() != 0 {
		t.Fatalf("newer tag = %+v, %d notifications", info, n.count())
	}
	w.announceDue(context.Background(), info.NewerTagAnnounceAt.Add(time.Second))
	if n.count() != 1 {
		t.Fatalf("notifications after the wait = %d", n.count())
	}
}

// A digest only a host's daemon reported doesn't start the wait of hosts
// the server checks itself.
func TestWatcherFirstSeenIgnoresHostReports(t *testing.T) {
	hosts := newFakeHosts((&fakeHost{id: "a1"}).run("lan.example/app:1", d("old"), nil))
	hosts.digests["a1"] = map[string]string{"lan.example/app:1": d("new")}
	reg := newFakeRegistry()
	reg.err["lan.example/app:1"] = imagecheck.ErrUnreachable
	w, _ := newTestWatcher(t, hosts, reg)
	w.SetMinAgeDays(func() int { return 3 })
	w.poll(context.Background(), nil)
	early := *mustGet(t, w, "a1", "lan.example/app:1").AnnounceAt

	time.Sleep(20 * time.Millisecond)
	delete(reg.err, "lan.example/app:1")
	reg.tags["lan.example/app:1"] = imagecheck.Manifest{Digest: d("new")}
	hosts.hosts["local"] = (&fakeHost{id: "local"}).run("lan.example/app:1", d("old"), nil)
	w.poll(context.Background(), &Targets{Hosts: []string{"local"}})
	if got := *mustGet(t, w, "local", "lan.example/app:1").AnnounceAt; !got.After(early) {
		t.Errorf("local announces at %v, taken from a1's report (%v)", got, early)
	}
}

// Raising the minimum age doesn't take back an update already announced.
func TestWatcherRaisedMinimumAgeKeepsAnnounced(t *testing.T) {
	hosts := newFakeHosts((&fakeHost{id: "local"}).run("nginx:1", d("old"), nil))
	reg := newFakeRegistry()
	reg.tags["nginx:1"] = imagecheck.Manifest{Digest: d("new")}
	w, n := newTestWatcher(t, hosts, reg)
	days := 0
	w.SetMinAgeDays(func() int { return days })
	w.poll(context.Background(), nil)
	days = 3
	w.poll(context.Background(), nil)
	if info := mustGet(t, w, "local", "nginx:1"); !info.UpdateAvailable || info.AnnounceAt != nil || n.count() != 1 {
		t.Fatalf("announced update after raising the minimum age = %+v, %d notifications", info, n.count())
	}
}
