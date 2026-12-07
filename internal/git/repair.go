package git

import (
	"errors"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/storage/filesystem/dotgit"
)

// Corruption reasons reported in repair logs and to the mirror repair observer.
const (
	CorruptionReasonEmptyPackfile     = "empty_packfile"
	CorruptionReasonObjectNotFound    = "object_not_found"
	CorruptionReasonReferenceNotFound = "reference_not_found"
	CorruptionReasonInvalidReference  = "invalid_reference"
	CorruptionReasonRefFileCorrupt    = "ref_file_corrupt"
	CorruptionReasonUnknown           = "unknown"
)

// corruptionClass maps go-git sentinel errors and message patterns to one corruption reason.
type corruptionClass struct {
	reason   string
	targets  []error
	patterns []string
}

// corruptionClasses lists the known corruption signatures. The order sets the
// reported reason when one error matches more than one class.
var corruptionClasses = []corruptionClass{
	{
		// Require the sentinel because remote error messages can contain the same text.
		reason:  CorruptionReasonEmptyPackfile,
		targets: []error{packfile.ErrEmptyPackfile},
	},
	{
		reason:   CorruptionReasonObjectNotFound,
		targets:  []error{plumbing.ErrObjectNotFound},
		patterns: []string{"object not found"},
	},
	{
		reason:   CorruptionReasonReferenceNotFound,
		targets:  []error{plumbing.ErrReferenceNotFound},
		patterns: []string{"reference not found"},
	},
	{
		reason:   CorruptionReasonInvalidReference,
		targets:  []error{git.ErrInvalidReference},
		patterns: []string{"invalid reference"},
	},
	{
		reason: CorruptionReasonRefFileCorrupt,
		targets: []error{
			dotgit.ErrEmptyRefFile,
			dotgit.ErrPackedRefsBadFormat,
			dotgit.ErrPackedRefsDuplicatedRef,
			dotgit.ErrSymRefTargetNotFound,
		},
	},
}

// IsCorruptionError checks if an error indicates repository corruption.
// It returns false for remote and connection failures, even if they contain a corruption error.
func IsCorruptionError(err error) bool {
	return corruptionReason(err) != CorruptionReasonUnknown
}

// corruptionReason returns the first matching reason, or CorruptionReasonUnknown
// if the error does not justify a repair. Sentinels take priority over text.
func corruptionReason(err error) string {
	if err == nil {
		return CorruptionReasonUnknown
	}

	// A focused fetch can fail differently from its fallback. Keep the mirror
	// if a remote failure would prevent a fresh clone.
	if isRemoteFailure(err) {
		return CorruptionReasonUnknown
	}

	for _, class := range corruptionClasses {
		if slices.ContainsFunc(class.targets, func(target error) bool {
			return errors.Is(err, target)
		}) {
			return class.reason
		}
	}

	msg := err.Error()

	for _, class := range corruptionClasses {
		if slices.ContainsFunc(class.patterns, func(pattern string) bool {
			return strings.Contains(msg, pattern)
		}) {
			return class.reason
		}
	}

	return CorruptionReasonUnknown
}

// sidebandErrorMarkers are the fixed parts of the go-git sideband demuxer errors.
// These errors contain server text and have no error type. go-git can also format
// them into other errors with %s, so the marker can be in the middle of the message.
var sidebandErrorMarkers = []string{
	"unexpected error: ", // Error channel message from the remote.
	"unknown channel ",   // Sideband packet with an unknown channel byte.
}

// isRemoteFailure reports whether err comes from the remote or the connection to it.
// Remote ERR lines and sideband errors contain server text, which can match a corruption pattern.
func isRemoteFailure(err error) bool {
	if _, ok := errors.AsType[*pktline.ErrorLine](err); ok {
		return true
	}

	msg := err.Error()

	if slices.ContainsFunc(sidebandErrorMarkers, func(marker string) bool {
		return strings.Contains(msg, marker)
	}) {
		return true
	}

	return isNonRecoverableError(err) || isTransientError(err) ||
		errors.Is(err, transport.ErrRepositoryNotFound) ||
		errors.Is(err, transport.ErrEmptyRemoteRepository)
}

// MirrorRepairObserver runs after each automatic deletion of a corrupt bare mirror.
// repository is the repository name and reason is one of the CorruptionReason constants.
type MirrorRepairObserver func(repository, reason string)

var mirrorRepairObserver atomic.Pointer[MirrorRepairObserver]

// SetMirrorRepairObserver configures an observer for automatic bare mirror repairs.
// A nil observer turns reporting off.
func SetMirrorRepairObserver(observer MirrorRepairObserver) {
	if observer == nil {
		mirrorRepairObserver.Store(nil)

		return
	}

	mirrorRepairObserver.Store(&observer)
}

func notifyMirrorRepairObserver(repository, reason string) {
	if observer := mirrorRepairObserver.Load(); observer != nil {
		(*observer)(repository, reason)
	}
}
