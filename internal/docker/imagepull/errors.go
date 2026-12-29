package imagepull

import "strings"

// IsTransientError reports temporary registry and containerd pull failures.
// Concurrent image pruning can cause this on the containerd image store
// (moby/moby#53321). A new pull can recover.
func IsTransientError(err error) bool {
	if err == nil {
		return false
	}

	msg := strings.ToLower(err.Error())

	return (strings.Contains(msg, "failed to resolve reference") && strings.Contains(msg, "502 bad gateway")) ||
		(strings.Contains(msg, "content digest sha256:") && strings.Contains(msg, ": not found")) ||
		(strings.Contains(msg, "parent snapshot sha256:") && strings.Contains(msg, "does not exist")) ||
		strings.Contains(msg, "lease does not exist") ||
		(strings.Contains(msg, "failed to lease content:") && strings.Contains(msg, "not found")) ||
		strings.Contains(msg, "failed commit on ref") ||
		(strings.Contains(msg, "failed to extract layer") && strings.Contains(msg, "no such file or directory")) ||
		strings.Contains(msg, "eof")
}
