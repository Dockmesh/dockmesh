package compose

import (
	"context"
	"testing"
)

// A stack with an environment override uses env_file and label_file files
// of its folder: the merge keeps them relative, and the deploying host (the
// server or a current agent) stages the checked bytes next to the merged
// file before it loads it.
func TestOverrideWithStackFolderFiles(t *testing.T) {
	ctx := context.Background()
	base := "services:\n  web:\n    image: nginx\n    env_file: [.env, app.env]\n    label_file: labels\n"
	overlay := "services:\n  web:\n    environment:\n      B: c\n    env_file: [prod.env]\n"
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"compose.yaml": base, "compose.prod.yaml": overlay,
		"app.env": "APP=1\n", "prod.env": "PROD=1\n", "labels": "team=ops\n",
	})
	refs, _, err := ReferencedFiles(ctx, dir, "app", ownEnvContent, "prod", []byte(base), []byte(overlay))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"app.env", "prod.env", "labels"} {
		if refs[f].Content == nil {
			t.Fatalf("%s not referenced: %v", f, refs)
		}
	}
	// A container rewrites a file after the check; the deploy must not see it.
	writeFiles(t, dir, map[string]string{"prod.env": "PROD=changed\n"})
	ctx = WithStackFiles(ctx, contentOf(refs))
	merged, err := MergeEnvironmentContent(ctx, dir, "app", ownEnvContent, "prod", []byte(base), []byte(overlay), true)
	if err != nil {
		t.Fatal(err)
	}

	staging, cleanup, err := NewStagingDir(t.TempDir(), "deploy-")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	writeFiles(t, staging, map[string]string{"compose.yaml": merged, ".env": ownEnvContent})
	if err := StageStackFiles(ctx, staging); err != nil {
		t.Fatal(err)
	}
	proj, err := LoadProject(ctx, staging, "app", ownEnvContent)
	if err != nil {
		t.Fatal(err)
	}
	web := proj.Services["web"]
	for k, want := range map[string]string{"APP": "1", "PROD": "1", "B": "c", "FOO": "bar"} {
		if v := web.Environment[k]; v == nil || *v != want {
			t.Errorf("%s = %v, want %s", k, v, want)
		}
	}
	if web.Labels["team"] != "ops" {
		t.Errorf("labels %v", web.Labels)
	}
}
