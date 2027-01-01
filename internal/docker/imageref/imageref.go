// Package imageref compares image references.
package imageref

import "github.com/distribution/reference"

// Equal reports whether a deployed image reference is the same image as the
// configured one.
//
// A literal comparison does not work. Swarm records the digest it resolved onto the
// reference it deployed (`nginx:1.27@sha256:...`) while a compose project normally
// configures a plain tag (`nginx:1.27`), so every tagged swarm service would be flagged
// on every deployment. The comparison therefore follows what the CONFIGURATION asks for:
//
//   - configured by tag: compare repository and tag, ignore any deployed digest
//   - configured by digest: compare repository and digest, ignore any tag
func Equal(configured, deployed string) bool {
	confNamed, confErr := reference.ParseNormalizedNamed(configured)
	deplNamed, deplErr := reference.ParseNormalizedNamed(deployed)

	if confErr != nil || deplErr != nil {
		// One side is not a reference we can reason about. Comparing the raw strings is
		// still better than declaring them equal.
		return configured == deployed
	}

	if reference.TrimNamed(confNamed).String() != reference.TrimNamed(deplNamed).String() {
		return false
	}

	if confCanonical, pinned := confNamed.(reference.Canonical); pinned {
		deplCanonical, ok := deplNamed.(reference.Canonical)

		return ok && confCanonical.Digest() == deplCanonical.Digest()
	}

	return refTag(confNamed) == refTag(deplNamed)
}

// refTag returns the tag of a reference, defaulting to `latest` when it carries none.
func refTag(named reference.Named) string {
	if tagged, ok := named.(reference.Tagged); ok {
		return tagged.Tag()
	}

	return "latest"
}
