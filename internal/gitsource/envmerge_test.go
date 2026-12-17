package gitsource

import (
	"slices"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/envfile"
)

// A variable the user disabled stays disabled through a git sync: the
// repository's default isn't added again and compose's ${VAR} doesn't
// add it empty.
func TestMergeKeepsDisabledKeys(t *testing.T) {
	stack := "A=1\n" + envfile.DisabledPrefix + "PW=old\n"
	repo := "A=default\nPW=changeme\nNEW=x\n"
	compose := "services:\n  app:\n    environment:\n      P: ${PW}\n"
	out, drift := mergeEnvFiles(stack, repo, compose)
	if !slices.Equal(drift.NewFromRepo, []string{"NEW"}) || len(drift.NewFromCompose) != 0 {
		t.Errorf("drift %+v", drift)
	}
	if strings.Contains(out, "PW=changeme") || !strings.Contains(out, envfile.DisabledPrefix+"PW=old") {
		t.Errorf("merged .env %q", out)
	}

	// A key disabled in the repository's file is never copied as live.
	out, drift = mergeEnvFiles("A=1\n", "A=1\n"+envfile.DisabledPrefix+"TOKEN=prod\n", "services: {}\n")
	if strings.Contains(out, "\nTOKEN=prod") || len(drift.NewFromRepo) != 0 {
		t.Errorf("repo's disabled key: %q %+v", out, drift)
	}
}
