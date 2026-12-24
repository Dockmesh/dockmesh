package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/config"
	"github.com/dockmesh/dockmesh/internal/db"
	"github.com/dockmesh/dockmesh/internal/pki"
	"github.com/dockmesh/dockmesh/internal/settings"
	"golang.org/x/term"
)

// cliLoadConfig loads the same config the server uses, without touching
// the database. Used by subcommands that only need paths/URLs (e.g.
// `ca export`, `config show`).
func cliLoadConfig() (*config.Config, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	return cfg, nil
}

// loadCLIDB opens the DB + runs pending migrations. Subcommands use
// this so they share the same data path the server boots from.
func loadCLIDB() (*config.Config, *sql.DB, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, fmt.Errorf("load config: %w", err)
	}
	database, err := db.Open(cfg.DBPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open db %q: %w", cfg.DBPath, err)
	}
	if err := db.Migrate(database); err != nil {
		database.Close()
		return nil, nil, fmt.Errorf("migrate: %w", err)
	}
	return cfg, database, nil
}

// cliAgentsService builds an agents.Service whose install commands use the
// same URLs as the running server. The listener cert is left alone; the
// server adds the agent URL's host to it on start.
func cliAgentsService(cfg *config.Config, database *sql.DB, mgr *pki.Manager) (*agents.Service, error) {
	st := settings.NewStore(database)
	if err := st.Load(context.Background()); err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	svc := agents.NewService(database, mgr, "", "")
	svc.UseEndpoints(agentEndpoints(cfg, st))
	svc.SetEnrollTokenTTL(cfg.AgentEnrollTokenTTL)
	return svc, nil
}

// readPassword reads a password from stdin without echoing. Falls back
// to plain ReadString when stdin is not a terminal (e.g. piped from
// a script). Use trim=true to strip the trailing newline for piped input.
func readPassword(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	if term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	b, err := io.ReadAll(os.Stdin)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(b), "\r\n"), nil
}

// printRootHelp is the top-level `dockmesh help` output.
func printRootHelp() {
	fmt.Fprint(os.Stderr, `dockmesh — container management platform

Usage: dockmesh [command] [flags]

Server:
  serve                  Start the HTTP + agent mTLS server (default if no command given)
  setup apply --file F   Set up a new install from a setup file (--dry-run checks it)
  setup example          Print an annotated setup file
  setup new-code         Print a one-time code for the setup wizard
  setup status           Say whether the setup is still unfinished

Admin:
  admin create           Create a user (--username --email --password --role)
  admin reset-password   Reset a user's password (--user --password)
  admin unlock           Clear a user's lockout (--user) — doesn't change the password
  admin list-users       List users

Database:
  db migrate             Run pending migrations
  db backup              Atomic SQLite snapshot (--out backup.db)

Agent PKI:
  ca export              Export the agent CA public cert (--out ca.pem)
  ca rotate              Rotate the agent CA (new key; all agents must re-enroll)
  ca reissue-server      Add names/IPs to the agent listener cert, same CA
                         (--add-san <name-or-ip>; use when moving to a new address)

Agent enrollment:
  enroll create          Generate a new enrollment token (--name)
  enroll revoke          Revoke an agent (--name or --id)
  enroll list            List agents

Secrets:
  secrets rotate         Rotate the secrets key

Migration:
  import compose-dir     Import stacks from a directory of compose files
                         (--path ./src [--prefix ...] [--force] [--dry-run])

Disaster recovery:
  restore                Restore DB + /stacks + /data from a system-backup
                         tarball (--from ./backup.tar.gz [--force] [--dry-run])

Host:
  system migrate-layout  Move the config to /etc/dockmesh and leave a symlink
                         (root; the installer runs it on upgrade);
                         --checkout <dir> writes one for a source checkout
  system write-unit      Write dockmesh.service from the built-in template
                         (root; the installer runs it; --restore puts the
                         previous unit back)
  update apply           Install the release the server staged, roll back if
                         it does not come up (root; run by dockmesh-update.service)

Diagnostics:
  config show            Print effective config (secrets redacted)
  doctor                 Run health checks (DB, docker, disk, TLS)
  completion bash|zsh|fish   Print shell completion script
  version                Print version and exit
  help                   This message

Run 'dockmesh <command> --help' for flags.
`)
}

const initRemoved = `dockmesh init was removed in 0.7.0. Use the setup wizard, or a setup file:
  dockmesh setup example > setup.yaml
  sudo dockmesh setup apply --file setup.yaml`
