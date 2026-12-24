package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/globalenv"
	"github.com/dockmesh/dockmesh/internal/scaling"
	"github.com/dockmesh/dockmesh/internal/secrets"
	"github.com/dockmesh/dockmesh/internal/stackhelper"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// A volume that only the stack's override declares, named from the
// encrypted .env and a global variable, is backed up like one of
// compose.yaml.
func TestStackBackupFollowsDeployedOverride(t *testing.T) {
	const base = "services:\n  app:\n    image: nginx\n    volumes: [\"cache:/c\"]\nvolumes:\n  cache: {}\n"
	const prod = "services:\n  app:\n    volumes: [\"data:/d\"]\nvolumes:\n  data:\n    name: ${SITE}-${TIER}-data\n"
	const staging = "services:\n  app:\n    volumes: [\"scratch:/s\"]\nvolumes:\n  scratch: {}\n"

	tests := []struct {
		name     string
		active   string
		deployed string
		want     []string
	}{
		{"no override", "", "", []string{"web_cache"}},
		{"default override", "prod", "", []string{"shop-live-data", "web_cache"}},
		{"override of the last deploy", "", "prod", []string{"shop-live-data", "web_cache"}},
		{"last deploy wins over the default", "staging", "prod", []string{"shop-live-data", "web_cache"}},
		{"deployed override deleted since", "staging", "gone", []string{"web_cache", "web_scratch"}},
		{"default override deleted since", "gone", "", []string{"web_cache"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			sec, err := secrets.New(filepath.Join(t.TempDir(), "key"), true)
			if err != nil {
				t.Fatal(err)
			}
			mgr, err := stacks.NewManager(t.TempDir(), sec)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := mgr.Create("web", base, "SITE=shop\n"); err != nil {
				t.Fatal(err)
			}
			dir, err := mgr.Dir("web")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, ".env.age")); err != nil {
				t.Fatalf("stack env not encrypted: %v", err)
			}
			for name, body := range map[string]string{"compose.prod.yaml": prod, "compose.staging.yaml": staging} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tt.active != "" {
				if _, err := scaling.SaveMeta(dir, &scaling.MetaFile{ActiveEnvironment: tt.active}); err != nil {
					t.Fatal(err)
				}
			}
			if tt.deployed != "" {
				if _, err := stacks.NewHistoryStore(database).RecordEnvironment(ctx, "web", "local", base, tt.deployed, "", "", nil); err != nil {
					t.Fatal(err)
				}
			}
			e := &Executor{db: database, stacks: mgr, globals: func(context.Context) ([]globalenv.Var, error) {
				return []globalenv.Var{{Key: "TIER", Value: "live"}}, nil
			}}
			env, err := e.stackEnv(ctx, dir, "web")
			if err != nil {
				t.Fatal(err)
			}

			vol := tarGz(t, map[string]string{"f": "x"})
			fake := &fakeHost{volumes: map[string][]byte{"web_cache": vol, "shop-live-data": vol, "web_scratch": vol}}
			var buf bytes.Buffer
			if _, err := tarStackWithVolumes(ctx, fake, nil, dir, "web", env, &buf); err != nil {
				t.Fatal(err)
			}
			res := &VerifyResult{Passed: true}
			verifyStackArchive(res, bytes.NewReader(buf.Bytes()))
			got := slices.Clone(res.Counts.Volumes)
			slices.Sort(got)
			if !res.Passed || !slices.Equal(got, tt.want) {
				t.Fatalf("volumes %v (passed %v), want %v", got, res.Passed, tt.want)
			}
		})
	}
}

// A link into another stack's folder is archived as a link, and stops the
// backup only when the compose file needs the variables behind it.
func TestStackBackupWithAHeldLink(t *testing.T) {
	const secret = "of-the-other-stack"
	for compose, ok := range map[string]bool{
		"services:\n  app:\n    image: nginx\n":        true,
		"services:\n  app:\n    image: nginx:${TAG}\n": false,
	} {
		mgr, err := stacks.NewManager(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()
		if _, err := mgr.Create("web", compose, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.Create("other", compose, "TOKEN="+secret+"\n"); err != nil {
			t.Fatal(err)
		}
		dir, err := mgr.Dir("web")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../other/.env", filepath.Join(dir, ".env")); err != nil {
			t.Fatal(err)
		}
		env, err := (&Executor{stacks: mgr}).stackEnv(t.Context(), dir, "web")
		if (err == nil) != ok || env.Env != "" {
			t.Errorf("%q: env %q (%v), want ok %v", compose, env.Env, err, ok)
		}
		var names []string
		if err := (*stackhelper.Helper)(nil).Walk(t.Context(), filepath.Dir(dir), dir, func(hdr *tar.Header, r io.Reader) error {
			names = append(names, hdr.Name+hdr.Linkname)
			if r == nil {
				return nil
			}
			b, err := io.ReadAll(r)
			if bytes.Contains(b, []byte(secret)) {
				t.Errorf("%s holds the other stack's value", hdr.Name)
			}
			return err
		}); err != nil || !slices.Contains(names, ".env../other/.env") {
			t.Errorf("archive holds %v (%v)", names, err)
		}
	}
}
