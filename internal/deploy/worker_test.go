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

func TestUsefulServiceOutput(t *testing.T) {
	in := "starting\n\nmissing DATABASE_URL\n5cce7871af60773c91828599ae278f264ad72411a00a4926d07ed03168e8c8b0\n2026-12-09 19:29:42.693373897 +0000 UTC m=+0.018238924 container died 5cce (image=x)\npodploy-app-crashy.service: Failed with result 'exit-code'.\n"
	got := usefulServiceOutput(in, 40)
	if len(got) != 3 || got[0] != "starting" || got[1] != "missing DATABASE_URL" {
		t.Fatalf("unexpected: %q", got)
	}
	if got := usefulServiceOutput(in, 1); len(got) != 1 || got[0] != "podploy-app-crashy.service: Failed with result 'exit-code'." {
		t.Fatalf("max not applied: %q", got)
	}
}
