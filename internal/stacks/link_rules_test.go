package stacks

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/linkguard"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/secrets"
)

const otherSecret = "TOKEN=of-the-other-stack\n"

// linkFixture is a server with the stacks "web" and "other" and a data
// folder of its own.
type linkFixture struct {
	m          *Manager
	web, other string // stack folders
	data       string // Dockmesh's data folder
}

func newLinkFixture(t *testing.T, encrypt bool) *linkFixture {
	t.Helper()
	m := newSumManager(t)
	sec, err := secrets.New(filepath.Join(t.TempDir(), "key"), encrypt)
	if err != nil {
		t.Fatal(err)
	}
	m.secrets = sec
	m.SetNotices(notices.NewService(m.sums.db))
	x := &linkFixture{m: m, data: t.TempDir()}
	linkguard.Set(linkguard.Paths{Dirs: []string{x.data}})
	t.Cleanup(func() { linkguard.Set(linkguard.Paths{}) })
	for name, env := range map[string]string{"web": "A=1\n", "other": otherSecret} {
		if _, err := m.Create(name, linkCompose, env); err != nil {
			t.Fatal(err)
		}
	}
	x.web, x.other = filepath.Join(m.Root(), "web"), filepath.Join(m.Root(), "other")
	return x
}

func (x *linkFixture) link(t *testing.T, file, target string) {
	t.Helper()
	if err := os.Remove(filepath.Join(x.web, file)); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	symlink(t, target, filepath.Join(x.web, file))
}

func (x *linkFixture) openNotices(t *testing.T) int {
	t.Helper()
	var n int
	if err := x.m.sums.db.QueryRow(`SELECT COUNT(*) FROM notices WHERE key = ? AND resolved_at IS NULL`, linkHeldNoticeKey("web")).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// held checks that nothing gives the linked file's content away and that
// saves and deploys are refused.
func (x *linkFixture) held(t *testing.T, file string) *LinkError {
	t.Helper()
	var held *LinkError
	if d, err := x.m.Get("web"); file != MetaFileName && file != "compose.prod.yaml" {
		if !errors.As(err, &held) {
			t.Fatalf("Get: %+v (%v)", d, err)
		}
	}
	if s, err := x.m.Snapshot("web"); !errors.As(err, &held) || s != nil {
		t.Fatalf("Snapshot: %+v (%v)", s, err)
	}
	if len(held.Links) != 1 || held.Links[0].File != file || strings.Contains(held.Error(), "of-the-other") {
		t.Fatalf("held links %+v: %v", held.Links, held)
	}
	d := x.m.GetHeld(held)
	if d.Env != "" || d.EnvVersion != "" || file == "compose.yaml" && (d.Compose != "" || d.ComposeVersion != "") {
		t.Errorf("shown: %+v", d)
	}
	changed, err := x.m.ModifiedOutside("web")
	if err != nil || !slices.Contains(changed, file) {
		t.Errorf("changed %v (%v)", changed, err)
	}
	if err := x.m.CheckGitDeploy(t.Context(), "web"); !errors.Is(err, ErrModifiedOutside) {
		t.Errorf("git deploy: %v", err)
	}
	var body string
	if err := x.m.sums.db.QueryRow(`SELECT body FROM notices WHERE key = ? AND resolved_at IS NULL`, linkHeldNoticeKey("web")).Scan(&body); err != nil || !strings.Contains(body, file+" → ") {
		t.Errorf("notice %q (%v)", body, err)
	}
	return held
}

// Every stack file linked to every kind of place that is never followed.
func TestLinksNeverFollowed(t *testing.T) {
	for _, encrypt := range []bool{false, true} {
		envFile := map[bool]string{false: ".env", true: ".env.age"}[encrypt]
		tests := []struct{ name, file, target string }{
			{"compose.yaml into the data folder", "compose.yaml", "DATA/dockmesh.db"},
			{"env into the data folder", envFile, "DATA/dockmesh.db"},
			{"meta file into the data folder", MetaFileName, "DATA/dockmesh.db"},
			{"override into the data folder", "compose.prod.yaml", "DATA/dockmesh.db"},
			{"env to this process's environment", envFile, "/proc/self/environ"},
			{"meta file into another stack", MetaFileName, "../other/" + MetaFileName},
		}
		if encrypt {
			tests = append(tests, []struct{ name, file, target string }{
				{"sealed env of another stack", ".env.age", "../other/.env.age"},
				{"sealed env anywhere", ".env.age", "SHARED"},
				{"sealed env in the own folder", ".env.age", "copy"},
			}...)
		}
		for _, tt := range tests {
			t.Run(map[bool]string{true: "sealed/", false: "plain/"}[encrypt]+tt.name, func(t *testing.T) {
				x := newLinkFixture(t, encrypt)
				write(t, filepath.Join(x.data, "dockmesh.db"), otherSecret)
				write(t, filepath.Join(x.other, MetaFileName), `{"active_environment":"prod"}`)
				shared := filepath.Join(t.TempDir(), "shared")
				sealed, _ := x.m.secrets.Encrypt([]byte(otherSecret))
				write(t, shared, string(sealed))
				write(t, filepath.Join(x.web, "copy"), string(sealed))
				target := strings.NewReplacer("DATA", x.data, "SHARED", shared).Replace(tt.target)
				x.link(t, tt.file, target)

				held := x.held(t, tt.file)
				if !held.Links[0].Blocked || held.Token() != "" {
					t.Errorf("link %+v can be confirmed", held.Links[0])
				}
				if err := x.m.ConfirmLinks(t.Context(), held); !errors.Is(err, ErrLinkHeld) {
					t.Errorf("confirmed: %v", err)
				}
				x.held(t, tt.file)
			})
		}
	}
}

// A link into another stack's folder is unusable until it is confirmed,
// then it works; a new target needs a new confirmation.
func TestLinkIntoAnotherStack(t *testing.T) {
	for _, file := range []string{".env", "compose.yaml", "compose.prod.yaml"} {
		for _, target := range []string{"../other/file", "ABS/file", "hop"} {
			t.Run(file+"/"+target, func(t *testing.T) {
				x := newLinkFixture(t, false)
				content := otherSecret
				if file != ".env" {
					content = linkCompose + "# of-the-other-stack\n"
				}
				write(t, filepath.Join(x.other, "file"), content)
				write(t, filepath.Join(x.other, "second"), content)
				symlink(t, filepath.Join(x.other, "file"), filepath.Join(x.web, "hop"))
				x.link(t, file, strings.Replace(target, "ABS", x.other, 1))

				held := x.held(t, file)
				l := held.Links[0]
				if l.Blocked || l.Stack != "other" || !strings.HasSuffix(l.Target, "/other/file") {
					t.Errorf("link %+v", l)
				}
				token := held.Token()
				if err := x.m.ConfirmLinks(t.Context(), held); err != nil {
					t.Fatal(err)
				}
				snap, err := x.m.Snapshot("web")
				if err != nil || len(snap.Changed) != 0 {
					t.Fatalf("after the confirmation: %+v (%v)", snap, err)
				}
				if got := map[string]string{".env": snap.Detail.Env, "compose.yaml": snap.Detail.Compose}[file]; file != "compose.prod.yaml" && got != content {
					t.Errorf("the stack holds %q", got)
				}
				if open := x.openNotices(t); open != 0 {
					t.Errorf("%d notices open", open)
				}

				// New content behind a confirmed link asks like any change.
				write(t, filepath.Join(x.other, "file"), content+"# more\n")
				if snap, err := x.m.Snapshot("web"); err != nil || !slices.Equal(snap.Changed, []string{file}) {
					t.Errorf("new content: %+v (%v)", snap, err)
				}
				x.link(t, file, "../other/second")
				if again := x.held(t, file); again.Token() == token {
					t.Error("the old confirmation fits the new target")
				}
			})
		}
	}
}

// A new stack that takes the name of a deleted one is not read through a
// link that was confirmed for the old one.
func TestConfirmedLinkEndsWithTheOtherStack(t *testing.T) {
	x := newLinkFixture(t, false)
	x.link(t, ".env", "../other/.env")
	if err := x.m.ConfirmLinks(t.Context(), x.held(t, ".env")); err != nil {
		t.Fatal(err)
	}
	if err := x.m.Delete(t.Context(), "other"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.m.Create("other", linkCompose, otherSecret); err != nil {
		t.Fatal(err)
	}
	x.held(t, ".env")
}

// Links to anywhere else keep working; a new one, or one with a new target,
// needs the confirmation of a changed file, which names the target.
func TestLinkElsewhere(t *testing.T) {
	x := newLinkFixture(t, false)
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first.env"), filepath.Join(dir, "second.env")
	// The content Dockmesh wrote itself, so only the link is new.
	write(t, first, "A=1\n")
	write(t, second, "A=1\n")
	for _, target := range []string{first, second} {
		x.link(t, ".env", target)
		if d, err := x.m.Get("web"); err != nil || d.Env != "A=1\n" {
			t.Fatalf("Get: %+v (%v)", d, err)
		}
		snap, err := x.m.Snapshot("web")
		if err != nil || !slices.Equal(snap.Changed, []string{".env"}) || snap.ChangeToken() == "" {
			t.Fatalf("Snapshot: %+v (%v)", snap, err)
		}
		if l := snap.ChangedLinks(); len(l) != 1 || l[0].Target != target {
			t.Errorf("links %+v, want %s", l, target)
		}
		if err := x.m.AcceptSnapshot(t.Context(), snap); err != nil {
			t.Fatal(err)
		}
		if snap, err := x.m.Snapshot("web"); err != nil || len(snap.Changed) != 0 {
			t.Errorf("after the confirmation: %+v (%v)", snap, err)
		}
	}
	// A confirmation of one target doesn't fit another with the same content.
	x.link(t, ".env", first)
	a, err := x.m.Snapshot("web")
	if err != nil {
		t.Fatal(err)
	}
	third := filepath.Join(dir, "third.env")
	write(t, third, "A=1\n")
	x.link(t, ".env", third)
	b, err := x.m.Snapshot("web")
	if err != nil {
		t.Fatal(err)
	}
	if a.SameFiles(b) || a.ChangeToken() == b.ChangeToken() {
		t.Error("both targets have the same confirmation")
	}
}

// An update finds links from before: those elsewhere go on without a
// question, one into another stack is held and named in a notice.
func TestLinksFromBeforeTheUpdate(t *testing.T) {
	x := newLinkFixture(t, false)
	shared := filepath.Join(t.TempDir(), "shared.env")
	write(t, shared, "A=1\n")
	x.link(t, ".env", shared)
	for range 2 {
		if err := x.m.CheckLinks(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if snap, err := x.m.Snapshot("web"); err != nil || len(snap.Changed) != 0 {
		t.Fatalf("an old link: %+v (%v)", snap, err)
	}
	// The recording happens once.
	next := filepath.Join(t.TempDir(), "next.env")
	write(t, next, "A=1\n")
	x.link(t, ".env", next)
	if err := x.m.CheckLinks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if snap, err := x.m.Snapshot("web"); err != nil || !slices.Equal(snap.Changed, []string{".env"}) {
		t.Errorf("a new link: %+v (%v)", snap, err)
	}

	x = newLinkFixture(t, false)
	// The old version recorded the content behind the link.
	x.link(t, ".env", "../other/.env")
	sum := EnvFile{Content: []byte(otherSecret)}.sum()
	if err := x.m.sums.set("web", ".env", sum); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := x.m.CheckLinks(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if open := x.openNotices(t); open != 1 {
		t.Errorf("%d notices after two starts", open)
	}
	x.held(t, ".env")
}

// A save refuses a held link it would replace, unless it is forced, and
// leaves the other stack's file alone.
func TestSaveOverAHeldLink(t *testing.T) {
	x := newLinkFixture(t, false)
	x.link(t, ".env", "../other/.env")
	in := SaveInput{Compose: linkCompose, Env: "B=2\n"}
	if _, _, err := x.m.Save("web", in); !errors.Is(err, ErrLinkHeld) {
		t.Fatalf("save: %v", err)
	}
	if target, err := os.Readlink(filepath.Join(x.web, ".env")); err != nil || target != "../other/.env" {
		t.Errorf("link %q (%v)", target, err)
	}
	// Without the right to read .env a save doesn't touch it.
	if _, _, err := x.m.Save("web", SaveInput{Compose: linkCompose, KeepEnv: true}); err != nil {
		t.Errorf("compose-only save: %v", err)
	}
	in.Force = true
	if d, _, err := x.m.Save("web", in); err != nil || len(d.ReplacedLinks) != 1 {
		t.Fatalf("forced save: %+v (%v)", d, err)
	}
	if d, err := x.m.Get("web"); err != nil || d.Env != "B=2\n" {
		t.Errorf("stack holds %+v (%v)", d, err)
	}
	if d, err := x.m.Get("other"); err != nil || d.Env != otherSecret {
		t.Errorf("other holds %+v (%v)", d, err)
	}
}

// A key rotation doesn't turn a linked .env.age into a file with the other
// stack's values.
func TestRotationSkipsALinkedEnv(t *testing.T) {
	x := newLinkFixture(t, true)
	x.link(t, ".env.age", "../other/.env.age")
	next, err := secrets.New(filepath.Join(t.TempDir(), "next"), true)
	if err != nil {
		t.Fatal(err)
	}
	n, unreadable, err := x.m.ReencryptAllBetween(x.m.secrets, next)
	if err != nil || n != 1 || len(unreadable) != 1 {
		t.Fatalf("%d, %v (%v)", n, unreadable, err)
	}
	if fi, err := os.Lstat(filepath.Join(x.web, ".env.age")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link is %v (%v)", fi, err)
	}
}

// A file that keeps changing between a regular file and a link never gives
// away the content behind the link.
func TestHeldLinkUnderASwap(t *testing.T) {
	x := newLinkFixture(t, false)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		env, tmp := filepath.Join(x.web, ".env"), filepath.Join(x.web, "tmp")
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.Symlink("../other/.env", tmp)
			_ = os.Rename(tmp, env)
			_ = os.WriteFile(tmp, []byte("A=1\n"), 0o600)
			_ = os.Rename(tmp, env)
		}
	})
	reads := 0
	// Reads that meet the link are refused. With little CPU that can be all
	// of them for a while, so go on until one went through.
	start := time.Now()
	for time.Since(start) < 500*time.Millisecond || (reads == 0 && time.Since(start) < 30*time.Second) {
		if d, err := x.m.Get("web"); err == nil {
			reads++
			if d.Env == otherSecret {
				t.Error("Get returned the other stack's environment")
				break
			}
		}
		if s, err := x.m.Snapshot("web"); err == nil && s.Detail.Env == otherSecret {
			t.Error("Snapshot returned the other stack's environment")
			break
		}
	}
	close(stop)
	wg.Wait()
	if reads == 0 {
		t.Error("no read went through")
	}
}

// A path that containers mount through a link is part of the question of a
// deploy, with its target, and needs a new answer when that changes.
func TestMountLinksNeedAConfirmation(t *testing.T) {
	x := newLinkFixture(t, false)
	snap := func(target string) *Snapshot {
		t.Helper()
		s, err := x.m.Snapshot("web")
		if err != nil {
			t.Fatal(err)
		}
		if err := x.m.AddMountLinks(s, []Link{MountLink("conf", target)}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, b := snap("/srv/a"), snap("/srv/b")
	if !slices.Equal(a.Changed, []string{"conf"}) || len(a.ChangedLinks()) != 1 || a.ChangedLinks()[0].Target != "/srv/a" {
		t.Fatalf("changed %v, links %v", a.Changed, a.ChangedLinks())
	}
	if a.ChangeToken() == b.ChangeToken() || a.SameFiles(b) || !slices.Equal(a.differing(b), []string{"conf"}) {
		t.Error("two targets look the same")
	}
	if err := x.m.AcceptSnapshot(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if s := snap("/srv/a"); len(s.Changed) != 0 {
		t.Errorf("asked again: %v", s.Changed)
	}
	if s := snap("/srv/b"); !slices.Equal(s.Changed, []string{"conf"}) {
		t.Errorf("new target: %v", s.Changed)
	}
}

// While .env is held, a confirmed compose.yaml stays visible and the values
// running containers may have are still known for masking.
func TestHeldEnvBesideAConfirmedCompose(t *testing.T) {
	x := newLinkFixture(t, false)
	x.link(t, "compose.yaml", "../other/compose.yaml")
	if err := x.m.ConfirmLinks(t.Context(), x.held(t, "compose.yaml")); err != nil {
		t.Fatal(err)
	}
	x.link(t, ".env", "../other/.env")
	if d := x.m.GetHeld(x.held(t, ".env")); d.Compose != linkCompose {
		t.Errorf("compose %q", d.Compose)
	}
	if env := x.m.EnvToMask("web"); env != otherSecret {
		t.Errorf("to mask: %q", env)
	}
	x.link(t, ".env", filepath.Join(x.data, "x"))
	write(t, filepath.Join(x.data, "x"), otherSecret)
	if env := x.m.EnvToMask("web"); env != "" {
		t.Errorf("read a blocked link: %q", env)
	}
}

// Compose files are shown to more people than an environment.
func TestComposeLinkToAnEnvironment(t *testing.T) {
	x := newLinkFixture(t, false)
	x.link(t, "compose.yaml", "../other/.env")
	if held := x.held(t, "compose.yaml"); held.Token() != "" {
		t.Error("can be confirmed")
	}
}
