package gitsource

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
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
	signer := func() ssh.Signer {
		_, k, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		s, err := ssh.NewSignerFromKey(k)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	hostKey := signer()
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

// within fails the test when fn takes longer than a stalled fetch may.
func within(t *testing.T, d time.Duration, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("still running after %s", d)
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
			within(t, 10*time.Second, func() {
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
		within(t, 10*time.Second, func() {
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

// A stack whose sync hangs is passed over: the others are synced, it is
// not started a second time, and Stop still ends it.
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
	s.syncFn = func(ctx context.Context, stack string) (*SyncResult, error) {
		mu.Lock()
		runs = append(runs, stack)
		mu.Unlock()
		if stack == "a-slow" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &SyncResult{}, nil
	}
	within(t, 10*time.Second, func() {
		s.pollDue(ctx)
		s.pollDue(ctx)
	})
	mu.Lock()
	slices.Sort(runs)
	if want := []string{"a-slow", "bb", "bb", "cc", "cc"}; !slices.Equal(runs, want) {
		t.Errorf("synced %v, want %v", runs, want)
	}
	mu.Unlock()
	within(t, 10*time.Second, s.Stop)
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
	within(t, 10*time.Second, func() { s.pollDue(ctx) })
}
