//go:build unix

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/dockmesh/dockmesh/internal/db"
	"github.com/dockmesh/dockmesh/internal/gitsource"
	"github.com/dockmesh/dockmesh/internal/layout"
)

// systemCarryKnownHosts copies root's known_hosts entries for the servers
// of SSH git sources to gitsource.KnownHostsFile, for installs that ran
// as root before: the service account can't read root's file. Hosts that
// have an entry there or in /etc/ssh/ssh_known_hosts are left alone.
func systemCarryKnownHosts() error {
	if os.Geteuid() != 0 {
		return errors.New("must run as root")
	}
	root, err := user.Lookup("root")
	if err != nil {
		return err
	}
	rootKnown := filepath.Join(root.HomeDir, ".ssh", "known_hosts")
	from, err := os.ReadFile(rootKnown)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	dbPath, err := unitDBPath()
	if err != nil {
		return err
	}
	if _, err := os.Lstat(dbPath); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	out, err := runAsService(context.Background(), self, dbStepTimeout, "update", updateGitSSHURLsCmd, "--db", dbPath)
	if err != nil {
		return err
	}
	var hosts []string
	for _, u := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if h, ok := gitsource.SSHHost(strings.TrimSpace(u)); ok {
			hosts = append(hosts, h)
		}
	}
	if len(hosts) == 0 {
		return nil
	}
	existing, err := os.ReadFile(gitsource.KnownHostsFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// A host the system file lists is known already; carrying root's key
	// could bring back one rotated there.
	known := existing
	if sys, err := os.ReadFile("/etc/ssh/ssh_known_hosts"); err == nil {
		known = append(append(append([]byte{}, existing...), '\n'), sys...)
	}
	lines := gitsource.CarryKnownHosts(from, known, hosts)
	if len(lines) == 0 {
		return nil
	}
	_, gid, err := serviceAccount()
	if err != nil {
		return err
	}
	if gid > math.MaxInt32 {
		return fmt.Errorf("the dockmesh group id %d is out of range", gid)
	}
	data := existing
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	data = append(data, []byte(strings.Join(lines, "\n")+"\n")...)
	if _, err := layout.WriteRootFile(gitsource.KnownHostsFile, data, 0, int(gid), 0o640); err != nil {
		return err
	}
	fmt.Printf("carried %d host keys of git servers from %s to %s\n", len(lines), rootKnown, gitsource.KnownHostsFile)
	return nil
}

// updateGitSSHURLs prints the repo URLs of SSH git sources, as the
// dockmesh account.
func updateGitSSHURLs(args []string) error {
	fs := flag.NewFlagSet("update "+updateGitSSHURLsCmd, flag.ExitOnError)
	dbPath := fs.String("db", "", "database file")
	_ = fs.Parse(args)
	if !filepath.IsAbs(*dbPath) {
		return errors.New("--db needs an absolute path")
	}
	if os.Geteuid() == 0 {
		return errors.New("runs as the dockmesh account, not as root")
	}
	conn, err := db.Open(*dbPath)
	if err != nil {
		return err
	}
	defer conn.Close()
	rows, err := conn.Query(`SELECT repo_url FROM stack_git_sources WHERE auth_kind = 'ssh'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			return err
		}
		fmt.Println(u)
	}
	return rows.Err()
}
