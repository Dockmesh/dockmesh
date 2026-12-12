package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/dockmesh/dockmesh/internal/config"
	"github.com/dockmesh/dockmesh/internal/db"
	"github.com/dockmesh/dockmesh/internal/secrets"
	"github.com/dockmesh/dockmesh/internal/secretsdb"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// runSecretsCmd handles `dockmesh secrets <subcommand>`. Only `rotate` is
// implemented.
func runSecretsCmd(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: dockmesh secrets rotate")
		os.Exit(2)
	}
	switch args[0] {
	case "rotate":
		if err := rotateSecrets(); err != nil {
			slog.Error("secrets rotate failed", "err", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand: %s\n", args[0])
		os.Exit(2)
	}
}

func rotateSecrets() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if !cfg.SecretsEncryptEnv {
		return fmt.Errorf("secrets encryption is disabled (DOCKMESH_SECRETS_ENCRYPT_ENV=false)")
	}

	live, err := secrets.New(cfg.SecretsKeyPath, true)
	if err != nil {
		return fmt.Errorf("load current key: %w", err)
	}
	stacksMgr, err := stacks.NewManager(cfg.StacksRoot, live)
	if err != nil {
		return fmt.Errorf("stacks manager: %w", err)
	}
	defer stacksMgr.Close()
	defer attachSumStore(stacksMgr, cfg.DBPath)()
	database, err := db.Open(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer database.Close()
	res, err := secretsdb.Rotate(context.Background(), live, stacksMgr, database)
	if errors.Is(err, secrets.ErrRotationRunning) {
		return err
	}
	if err != nil {
		return fmt.Errorf("%w\nRestart dockmesh if it is running: some secrets may already use the new key, which it doesn't know yet", err)
	}

	fmt.Printf("rotation complete: %d .env.age files and %d stored secrets re-encrypted\n", res.Stacks, res.Secrets)
	for _, l := range res.Left {
		fmt.Printf("not readable with any known key, enter it again: %s\n", l)
	}
	if res.Late {
		fmt.Println("secrets saved during the rotation may still need the previous key; rotate once more")
	}
	fmt.Printf("new recipient: %s\n", live.PublicRecipient())
	fmt.Printf("previous keys kept in: %s.history\n", cfg.SecretsKeyPath)
	fmt.Println()
	fmt.Println("!! If dockmesh is currently running, restart it now:")
	fmt.Println("     systemctl restart dockmesh   (or kill + start)")
	fmt.Println("   Otherwise the running process keeps the OLD key cached")
	fmt.Println("   in memory and every stack read will 500 with")
	fmt.Println("   'decrypt: identity did not match any of the recipients'.")
	fmt.Println("   For live rotation without restart, use the UI button:")
	fmt.Println("     Settings → Encryption key → Rotate key…")
	fmt.Println()
	fmt.Println("reminder: encrypted backups are not re-encrypted. They open with the")
	fmt.Println("previous keys in the .history file, so keep that file.")
	return nil
}
