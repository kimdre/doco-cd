package imageref

import "testing"

func TestEqual(t *testing.T) {
	t.Parallel()

	const (
		digestA = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		digestB = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)

	tests := []struct {
		name       string
		configured string
		deployed   string
		want       bool
	}{
		{name: "identical tags", configured: "nginx:1.27", deployed: "nginx:1.27", want: true},
		{name: "familiar and fully qualified are the same image", configured: "nginx", deployed: "docker.io/library/nginx:latest", want: true},
		{name: "different tag is a change", configured: "nginx:1.28", deployed: "nginx:1.27", want: false},
		{name: "different repository is a change", configured: "nginx:1.27", deployed: "httpd:1.27", want: false},
		// Swarm pins the digest it resolved onto the deployed reference. A tag-based
		// configuration must ignore it, otherwise every tagged swarm service reads as
		// changed on every deployment.
		{name: "swarm deployed digest is ignored for a tag-based config", configured: "nginx:1.27", deployed: "nginx:1.27@" + digestA, want: true},
		{name: "swarm deployed digest is ignored, tag still compared", configured: "nginx:1.28", deployed: "nginx:1.27@" + digestA, want: false},
		// A digest-pinned configuration means the digest IS the identity.
		{name: "digest pinned config matches same digest", configured: "nginx@" + digestA, deployed: "nginx@" + digestA, want: true},
		{name: "digest pinned config matches same digest under any tag", configured: "nginx@" + digestA, deployed: "nginx:1.27@" + digestA, want: true},
		{name: "digest pinned config sees a different digest", configured: "nginx@" + digestA, deployed: "nginx@" + digestB, want: false},
		{name: "digest pinned config against an undigested deployment", configured: "nginx@" + digestA, deployed: "nginx:1.27", want: false},
		{name: "unparsable refs fall back to raw comparison", configured: "NOT A REF", deployed: "NOT A REF", want: true},
		{name: "unparsable ref against a real one", configured: "NOT A REF", deployed: "nginx:1.27", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := Equal(tc.configured, tc.deployed); got != tc.want {
				t.Fatalf("Equal(%q, %q) = %v, want %v", tc.configured, tc.deployed, got, tc.want)
			}
		})
	}
}
