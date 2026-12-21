package gitsource

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	sshauth "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// sshStage is where a test SSH server stops answering.
type sshStage int

const (
	stallHandshake sshStage = iota
	stallSession
	stallExec
	stallOutput
	serveGit // answers with git-upload-pack
)

// startSSH runs an SSH server and returns its address and client auth that
// trusts its host key.
func startSSH(t *testing.T, stage sshStage) (string, *sshauth.PublicKeys) {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostKey, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(hostKey)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu    sync.Mutex
		conns []net.Conn
	)
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			if stage != stallHandshake {
				go serveSSH(c, cfg, stage)
			}
		}
	}()

	addr := ln.Addr().String()
	known := filepath.Join(t.TempDir(), "known_hosts")
	line := knownhosts.Line([]string{knownhosts.Normalize(addr)}, hostKey.PublicKey())
	if err := os.WriteFile(known, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSH_KNOWN_HOSTS", known)
	_, clientKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(clientKey, "")
	if err != nil {
		t.Fatal(err)
	}
	pk, err := sshauth.NewPublicKeys("git", pem.EncodeToMemory(block), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := setKnownHosts(pk, "ssh://git@"+addr+"/repo.git"); err != nil {
		t.Fatal(err)
	}
	return addr, pk
}

func serveSSH(c net.Conn, cfg *ssh.ServerConfig, stage sshStage) {
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if stage == stallSession {
			continue
		}
		ch, chReqs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			for req := range chReqs {
				if req.Type != "exec" || stage == stallExec {
					continue
				}
				_ = req.Reply(true, nil)
				if stage == stallOutput {
					continue
				}
				var p struct{ Command string }
				_ = ssh.Unmarshal(req.Payload, &p)
				_, dir, _ := strings.Cut(p.Command, " ")
				cmd := exec.Command("git-upload-pack", strings.Trim(dir, "'")) // #nosec G204 -- test repository
				cmd.Stdin, cmd.Stdout = ch, ch
				_ = cmd.Run()
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
				_ = ch.Close()
			}
		}()
	}
}

func authOf(pk *sshauth.PublicKeys) transportAuth {
	return func() (transport.AuthMethod, error) { return pk, nil }
}

const stuckAfter = 10 * time.Second

// within fails the test when fn takes longer than stuckAfter.
func within(t *testing.T, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(stuckAfter):
		t.Fatalf("still running after %s", stuckAfter)
	}
}

func TestSSHFetchEndsWithItsContext(t *testing.T) {
	for name, stage := range map[string]sshStage{
		"handshake": stallHandshake, "session": stallSession, "exec": stallExec, "output": stallOutput,
	} {
		t.Run(name, func(t *testing.T) {
			addr, pk := startSSH(t, stage)
			s := New(nil, nil, nil, t.TempDir(), nil)
			src := &Source{StackName: "web", RepoURL: "ssh://git@" + addr + "/repo.git", Branch: "main"}
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			within(t, func() {
				if _, err := s.cloneOrPull(ctx, src, s.cloneDir("web"), authOf(pk)); err == nil {
					t.Error("clone from a stalled server succeeded")
				}
			})
		})
	}
}

func TestSSHCloneAndFetch(t *testing.T) {
	if _, err := exec.LookPath("git-upload-pack"); err != nil {
		t.Skip("git is not installed")
	}
	repoDir := t.TempDir()
	repo, err := git.PlainInitWithOptions(repoDir, &git.PlainInitOptions{
		InitOptions: git.InitOptions{DefaultBranch: plumbing.NewBranchReferenceName("main")},
	})
	if err != nil {
		t.Fatal(err)
	}
	addr, pk := startSSH(t, serveGit)
	s := New(nil, nil, nil, t.TempDir(), nil)
	src := &Source{StackName: "web", RepoURL: "ssh://git@" + addr + repoDir, Branch: "main"}
	for _, step := range []string{"clone", "fetch"} {
		commitCompose(t, repo, repoDir, step)
		head, err := repo.Head()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		sha, err := s.cloneOrPull(ctx, src, s.cloneDir("web"), authOf(pk))
		cancel()
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if sha != head.Hash().String() {
			t.Errorf("%s: sha = %s, want %s", step, sha, head.Hash())
		}
	}
	sshFetches.Range(func(id, _ any) bool {
		t.Errorf("fetch %v still registered", id)
		return true
	})
}

func TestSyncStopsWaitingForAStalledServer(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	s, _ := newWebhookTestService(t, false)
	s.fetchTimeout = 200 * time.Millisecond
	ctx := context.Background()
	if _, err := s.Configure(ctx, "web", Input{RepoURL: srv.URL + "/web.git"}); err != nil {
		t.Fatal(err)
	}
	undone := false
	for name, run := range map[string]func() error{
		"sync":       func() error { _, err := s.Sync(ctx, "web"); return err },
		"first sync": func() error { _, err := s.FirstSync(ctx, "web", func(bool) { undone = true }); return err },
	} {
		within(t, func() {
			if err := run(); !errors.Is(err, ErrFetchTimeout) {
				t.Errorf("%s: err = %v, want ErrFetchTimeout", name, err)
			}
		})
	}
	if !undone {
		t.Error("the timed out first sync was not undone")
	}
	src, err := s.Get(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(src.LastSyncError, ErrFetchTimeout.Error()) || src.LastSyncAt == nil {
		t.Errorf("last sync = %v %q, want the timeout recorded", src.LastSyncAt, src.LastSyncError)
	}
}

// A stack whose sync hangs is passed over: the others are synced and it is
// not started a second time.
func TestPollPassesOverASlowStack(t *testing.T) {
	s, _ := newWebhookTestService(t, false)
	s.patience = 50 * time.Millisecond
	ctx := context.Background()
	for _, name := range []string{"a-slow", "bb", "cc"} {
		if _, err := s.Configure(ctx, name, Input{RepoURL: "https://example.com/" + name + ".git"}); err != nil {
			t.Fatal(err)
		}
	}
	var (
		mu   sync.Mutex
		runs []string
	)
	release := make(chan struct{})
	s.syncFn = func(_ context.Context, stack string) (*SyncResult, error) {
		mu.Lock()
		runs = append(runs, stack)
		mu.Unlock()
		if stack == "a-slow" {
			<-release
		}
		return &SyncResult{}, nil
	}
	within(t, func() {
		s.pollDue(ctx)
		s.pollDue(ctx)
	})
	mu.Lock()
	slices.Sort(runs)
	if want := []string{"a-slow", "bb", "bb", "cc", "cc"}; !slices.Equal(runs, want) {
		t.Errorf("synced %v, want %v", runs, want)
	}
	mu.Unlock()
	close(release)
	within(t, s.Stop)
}

// Stacks known to be slow don't hold the poller up again, and only a few
// of them sync at a time.
func TestPollRunsSlowStacksAside(t *testing.T) {
	s, _ := newWebhookTestService(t, false)
	s.patience = time.Hour
	ctx := context.Background()
	const slow = 3 * maxSlowSyncs
	for i := range slow {
		name := fmt.Sprintf("slow%d", i)
		if _, err := s.Configure(ctx, name, Input{RepoURL: "https://example.com/x.git"}); err != nil {
			t.Fatal(err)
		}
		s.setSlow(name, true)
		if _, err := s.db.ExecContext(ctx, `UPDATE stack_git_sources SET last_sync_at = ? WHERE stack_name = ?`,
			time.Now().Add(-24*time.Hour+time.Duration(i)*time.Minute), name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Configure(ctx, "web", Input{RepoURL: "https://example.com/web.git"}); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	started := make(chan string, slow+1)
	s.syncFn = func(_ context.Context, stack string) (*SyncResult, error) {
		started <- stack
		if stack != "web" {
			<-release
		}
		return &SyncResult{}, nil
	}
	within(t, func() { s.pollDue(ctx) })
	seen := map[string]bool{}
	within(t, func() {
		for len(seen) < maxSlowSyncs+1 {
			seen[<-started] = true
		}
	})
	if !seen["web"] {
		t.Error("the fast stack was not synced")
	}
	for i := range maxSlowSyncs {
		if name := fmt.Sprintf("slow%d", i); !seen[name] {
			t.Errorf("%s waited longest and got no slot", name)
		}
	}
	select {
	case name := <-started:
		t.Errorf("%s started beyond the limit of %d", name, maxSlowSyncs)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	within(t, s.Stop)
	for name := range seen {
		if s.isSlow(name) {
			t.Errorf("%s still counts as slow after a quick sync", name)
		}
	}
}

func TestPollAsideAfterStopReleasesTheStack(t *testing.T) {
	s, _ := newWebhookTestService(t, false)
	s.Stop()
	s.pollAside(context.Background(), "web")
	if !s.stackLock("web").TryLock() {
		t.Error("the stack stayed locked")
	}
	if n := len(s.slowSlots); n != 0 {
		t.Errorf("%d slots still taken", n)
	}
}

// Stop ends a stalled fetch, and the sync error is not blamed on it.
func TestStopEndsAPolledFetch(t *testing.T) {
	reached := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		reached <- struct{}{}
		<-r.Context().Done()
	}))
	defer srv.Close()
	s, _ := newWebhookTestService(t, false)
	ctx := context.Background()
	if _, err := s.Configure(ctx, "web", Input{RepoURL: srv.URL + "/web.git"}); err != nil {
		t.Fatal(err)
	}
	go s.pollDue(ctx)
	within(t, func() { <-reached })
	within(t, s.Stop)
	src, err := s.Get(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	if src.LastSyncError != "" {
		t.Errorf("last sync error = %q", src.LastSyncError)
	}
}

// The synced commit is recorded before its deploy, so a deploy cut off by
// a restart would never be made up for.
func TestStopWaitsForAPolledDeploy(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	repoDir := t.TempDir()
	repo, err := git.PlainInitWithOptions(repoDir, &git.PlainInitOptions{
		InitOptions: git.InitOptions{DefaultBranch: plumbing.NewBranchReferenceName("main")},
	})
	if err != nil {
		t.Fatal(err)
	}
	commitCompose(t, repo, repoDir, "1")

	deploying, finish := make(chan struct{}), make(chan struct{})
	deployed := make(chan error, 1)
	s := New(database, nil, mgr, t.TempDir(), func(ctx context.Context, _ string) (any, error) {
		close(deploying)
		<-finish
		deployed <- ctx.Err()
		return nil, ctx.Err()
	})
	ctx := context.Background()
	if _, err := s.Configure(ctx, "web", Input{RepoURL: repoDir, AutoDeploy: true}); err != nil {
		t.Fatal(err)
	}
	go s.pollDue(ctx)
	within(t, func() { <-deploying })
	stopped := make(chan struct{})
	go func() { defer close(stopped); s.Stop() }()
	<-s.runCtx.Done()
	close(finish)
	within(t, func() { <-stopped })
	if err := <-deployed; err != nil {
		t.Errorf("the deploy was cut off: %v", err)
	}
}

func TestStopKeepsAPendingDeploy(t *testing.T) {
	s, _ := newWebhookTestService(t, false)
	ctx := context.Background()
	if _, err := s.Configure(ctx, "web", Input{RepoURL: "https://example.com/web.git", AutoDeploy: true}); err != nil {
		t.Fatal(err)
	}
	s.setPending(ctx, "web", "abc", "deploy")
	deploying := make(chan struct{})
	s.SetDeployNow(func(ctx context.Context, stack string) (any, error) {
		if err := s.ClearPending(ctx, stack); err != nil {
			return nil, err
		}
		close(deploying)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	s.StackReleased("web", nil)
	within(t, func() { <-deploying })
	within(t, s.Stop)
	src, err := s.Get(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	if src.PendingDeploy == nil || src.PendingDeploy.SHA != "abc" {
		t.Errorf("pending = %+v, want abc", src.PendingDeploy)
	}
}

// A first sync or webhook sync in progress doesn't hold the poller up.
func TestPollSkipsAStackBeingSynced(t *testing.T) {
	s, _ := newWebhookTestService(t, false)
	s.patience = time.Hour
	ctx := context.Background()
	if _, err := s.Configure(ctx, "web", Input{RepoURL: "https://example.com/web.git"}); err != nil {
		t.Fatal(err)
	}
	mu := s.stackLock("web")
	mu.Lock()
	defer mu.Unlock()
	within(t, func() { s.pollDue(ctx) })
}
