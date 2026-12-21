package source

import (
	"net/url"
	"testing"

	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

func TestGitAuthIsScopedToHost(t *testing.T) {
	a := Auth{GitHost: "git.example.com", GitToken: "tok"}
	u, _ := url.Parse("https://git.example.com/org/repo.git")
	m, err := gitAuth(u, a)
	if err != nil {
		t.Fatal(err)
	}
	if b, ok := m.(*githttp.BasicAuth); !ok || b.Password != "tok" {
		t.Fatalf("expected token auth, got %#v", m)
	}
	other, _ := url.Parse("https://evil.example.org/org/repo.git")
	if m, _ := gitAuth(other, a); m != nil {
		t.Fatal("token must not be sent to a different host")
	}
	ssh, _ := url.Parse("ssh://git@git.example.com/org/repo.git")
	if m, err := gitAuth(ssh, a); m != nil || err != nil {
		t.Fatalf("no ssh key configured, expected no auth: %v %v", m, err)
	}
	a.GitSSHKey = "/nonexistent"
	if _, err := gitAuth(ssh, a); err == nil {
		t.Fatal("missing key file must be an error")
	}
}
