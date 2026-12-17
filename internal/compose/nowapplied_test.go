package compose

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestNowApplied(t *testing.T) {
	dir := t.TempDir()
	yaml := `services:
  app:
    image: busybox
    mem_limit: 64m
    security_opt: ["no-new-privileges:true"]
    scale: 2
    deploy:
      replicas: 2
      placement: {constraints: ["node.role==manager"]}
  plain:
    image: busybox
`
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	proj, err := LoadProject(context.Background(), dir, "na", "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range NowApplied(proj) {
		got = append(got, w.Service+" "+w.Key)
	}
	slices.Sort(got)
	if want := []string{"app mem_limit", "app security_opt"}; !slices.Equal(got, want) {
		t.Errorf("NowApplied = %q, want %q", got, want)
	}
}
