package onepassword

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// itemPathPrefix marks a bulk path as a vault item path. Other bulk paths are Environment names or IDs.
const itemPathPrefix = "op://"

var errInvalidItemPath = errors.New("invalid item path")

// OPItemPath is a parsed vault item path in the format "op://<vault>/<item>[/<section>]".
// Vault, item, and section are names or IDs.
type OPItemPath struct {
	Vault   string
	Item    string
	Section string
}

// isItemPath reports whether a bulk path points to a vault item instead of an Environment.
func isItemPath(path string) bool {
	return len(path) >= len(itemPathPrefix) && strings.EqualFold(path[:len(itemPathPrefix)], itemPathPrefix)
}

// ParseOPItemPath parses a vault item path for bulk secret fetching.
// Segments can be URL-encoded. A trailing slash is ignored.
func ParseOPItemPath(path string) (*OPItemPath, error) {
	if !isItemPath(path) {
		return nil, fmt.Errorf("%w %q: the path must start with %q", errInvalidItemPath, path, itemPathPrefix)
	}

	rest := path[len(itemPathPrefix):]

	if strings.Contains(rest, "?") {
		return nil, fmt.Errorf("%w %q: query parameters such as attribute are not supported", errInvalidItemPath, path)
	}

	parts := strings.Split(strings.TrimSuffix(rest, "/"), "/")
	if len(parts) != 2 && len(parts) != 3 {
		return nil, fmt.Errorf("%w %q: expected op://<vault>/<item> or op://<vault>/<item>/<section>", errInvalidItemPath, path)
	}

	segments := make([]string, 0, len(parts))

	for _, part := range parts {
		decoded, err := url.PathUnescape(part)
		if err != nil {
			return nil, fmt.Errorf("%w %q: failed to decode segment: %w", errInvalidItemPath, path, err)
		}

		if strings.TrimSpace(decoded) == "" {
			return nil, fmt.Errorf("%w %q: empty segment", errInvalidItemPath, path)
		}

		segments = append(segments, decoded)
	}

	out := &OPItemPath{Vault: segments[0], Item: segments[1]}
	if len(segments) == 3 {
		out.Section = segments[2]
	}

	return out, nil
}
