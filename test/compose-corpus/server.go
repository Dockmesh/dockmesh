package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// server is a throwaway Dockmesh with its own data directory.
type server struct {
	cmd    *exec.Cmd
	client *dockmesh
	done   chan struct{}
}

func startServer(ctx context.Context, bin, dir string) (*server, error) {
	bin, err := filepath.Abs(bin)
	if err != nil {
		return nil, err
	}
	data, stacks := filepath.Join(dir, "data"), filepath.Join(dir, "stacks")
	for _, d := range []string{data, stacks} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	addr := l.Addr().String()
	_ = l.Close()
	env := append(cleanEnv(),
		"DOCKMESH_DB_PATH="+filepath.Join(data, "dockmesh.db"),
		"DOCKMESH_STACKS_ROOT="+stacks,
		"DOCKMESH_SECRETS_PATH="+filepath.Join(data, "secrets.env"),
		"DOCKMESH_SECRETS_KEY_PATH="+filepath.Join(data, "secrets.age-key"),
		"DOCKMESH_AUDIT_GENESIS_PATH="+filepath.Join(data, "audit-genesis.sha256"),
		"DOCKMESH_HTTP_ADDR="+addr,
		"DOCKMESH_AGENT_LISTEN=127.0.0.1:0",
		"DOCKMESH_BASE_URL=http://"+addr,
		"DOCKMESH_SCANNER_ENABLED=false",
		// Otherwise it adopts a dockmesh-proxy of another Dockmesh on this host.
		"DOCKMESH_PROXY_ENABLED=false",
	)

	password := rand.Text()
	admin := exec.CommandContext(ctx, bin, "admin", "create", "--username", "admin", "--role", "admin")
	admin.Env, admin.Dir, admin.Stdin = env, dir, bytes.NewBufferString(password+"\n")
	if _, err := output(admin); err != nil {
		return nil, fmt.Errorf("create the admin: %w", err)
	}

	logFile, err := os.Create(filepath.Join(dir, "server.log"))
	if err != nil {
		return nil, err
	}
	s := &server{cmd: exec.Command(bin, "serve"), done: make(chan struct{}),
		client: &dockmesh{url: "http://" + addr, host: "local", stacksRoot: stacks, stackDirs: stacks}}
	s.cmd.Env, s.cmd.Dir, s.cmd.Stdout, s.cmd.Stderr = env, dir, logFile, logFile
	if err := s.cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, err
	}
	go func() {
		_ = s.cmd.Wait()
		_ = logFile.Close()
		close(s.done)
	}()
	if err := s.signIn(ctx, password); err != nil {
		s.stop()
		b, _ := os.ReadFile(logFile.Name())
		return nil, fmt.Errorf("start dockmesh: %w\n%s", err, tail(string(b), 2000))
	}
	return s, nil
}

// signIn waits for the server and swaps the password for an API token,
// because a session token is shorter than a run.
func (s *server) signIn(ctx context.Context, password string) error {
	deadline := time.Now().Add(time.Minute)
	for s.client.request(ctx, http.MethodGet, "/health", nil, nil, nil) != nil {
		select {
		case <-s.done:
			return errors.New("the server exited")
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
		if time.Now().After(deadline) {
			return errors.New("the server did not answer within a minute")
		}
	}
	var session struct {
		Token string `json:"access_token"`
	}
	if err := s.client.request(ctx, http.MethodPost, "/auth/login", nil, map[string]string{"username": "admin", "password": password}, &session); err != nil {
		return err
	}
	s.client.token = session.Token
	var created struct {
		Token string `json:"token"`
	}
	if err := s.client.request(ctx, http.MethodPost, "/settings/api-tokens", nil, map[string]string{"name": "compose-corpus"}, &created); err != nil {
		return err
	}
	if created.Token == "" {
		return errors.New("the server returned no API token")
	}
	s.client.token = created.Token
	return nil
}

func (s *server) stop() {
	_ = s.cmd.Process.Signal(os.Interrupt)
	select {
	case <-s.done:
	case <-time.After(20 * time.Second):
		_ = s.cmd.Process.Kill()
		<-s.done
	}
}
