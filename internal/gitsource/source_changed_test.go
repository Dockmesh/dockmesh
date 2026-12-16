package gitsource

import "testing"

func TestSameRepo(t *testing.T) {
	base := Source{RepoURL: "https://a/x.git", Branch: "main", PathInRepo: "."}
	for name, change := range map[string]func(*Source){
		"repository": func(s *Source) { s.RepoURL = "https://b/x.git" },
		"branch":     func(s *Source) { s.Branch = "dev" },
		"path":       func(s *Source) { s.PathInRepo = "sub" },
		"new row":    func(s *Source) { s.CreatedAt = s.CreatedAt.AddDate(0, 0, 1) },
	} {
		other := base
		change(&other)
		if sameRepo(&base, &other) {
			t.Errorf("%s: counts as the same source", name)
		}
	}
	other := base
	other.AutoDeploy, other.LastSyncSHA = true, "abc"
	if !sameRepo(&base, &other) {
		t.Error("a changed setting counts as another source")
	}
}
