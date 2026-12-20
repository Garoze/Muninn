package e2e_test

import "testing"

func TestSplitImageRef(t *testing.T) {
	cases := []struct {
		ref, repo, tag, digest string
	}{
		{"localhost:5000/muninn:e2e@sha256:abc", "localhost:5000/muninn", "e2e", "sha256:abc"},
		{"localhost:5000/muninn@sha256:abc", "localhost:5000/muninn", "", "sha256:abc"},
		{"localhost:5000/muninn:e2e", "localhost:5000/muninn", "e2e", ""},
		{"ghcr.io/garoze/muninn:local", "ghcr.io/garoze/muninn", "local", ""},
		{"localhost:5000/muninn", "localhost:5000/muninn", "latest", ""},
		{"muninn", "muninn", "latest", ""},
	}
	for _, c := range cases {
		repo, tag, digest := splitImageRef(c.ref)
		if repo != c.repo || tag != c.tag || digest != c.digest {
			t.Errorf("splitImageRef(%q) = (%q, %q, %q), want (%q, %q, %q)",
				c.ref, repo, tag, digest, c.repo, c.tag, c.digest)
		}
	}
}
