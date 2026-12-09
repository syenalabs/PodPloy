package deploy

import "testing"

func TestBranchValidation(t *testing.T) {
	for _, branch := range []string{"main", "release/2026.12", "feature_login"} {
		if !validBranch(branch) {
			t.Errorf("expected valid branch %q", branch)
		}
	}
	for _, branch := range []string{"-upload-pack", "../main", "main;rm -rf /", "a b"} {
		if validBranch(branch) {
			t.Errorf("expected invalid branch %q", branch)
		}
	}
}
func TestRepositoryURLValidation(t *testing.T) {
	for _, url := range []string{"https://github.com/org/repo.git", "http://gitea.lan/org/repo.git"} {
		if !validRepoURL(url) {
			t.Errorf("expected valid URL %q", url)
		}
	}
	for _, url := range []string{"ssh://git@github.com/org/repo.git", "file:///etc/passwd", "https://user:pass@example.com/repo.git", "not-a-url"} {
		if validRepoURL(url) {
			t.Errorf("expected invalid URL %q", url)
		}
	}
}
