package git

import (
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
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
// reported reason when one error matches more than one class. An empty
// packfile comes first: its fetch error is often joined with a
// NoMatchingRefSpecError from the tag fallback, and the packfile is the cause.
var corruptionClasses = []corruptionClass{
	{
		// The remote sent no objects although go-git asked for some. The local
		// object store disagrees with its own refs, so later fetches fail the same way.
		reason:   CorruptionReasonEmptyPackfile,
		targets:  []error{packfile.ErrEmptyPackfile},
		patterns: []string{"empty packfile"},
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

// IsCorruptionError checks if an error indicates repository corruption rather than a transient failure.
func IsCorruptionError(err error) bool {
	return matchCorruptionClass(err) != nil
}

// corruptionReason returns the reason label for a corruption error.
// It returns CorruptionReasonUnknown when err does not match a known class.
func corruptionReason(err error) string {
	if class := matchCorruptionClass(err); class != nil {
		return class.reason
	}

	return CorruptionReasonUnknown
}

// matchCorruptionClass returns the first corruption class that matches err.
// Sentinel matches take priority over message patterns, because go-git can
// wrap or join errors so that only their text stays available.
func matchCorruptionClass(err error) *corruptionClass {
	if err == nil {
		return nil
	}

	for i := range corruptionClasses {
		if slices.ContainsFunc(corruptionClasses[i].targets, func(target error) bool {
			return errors.Is(err, target)
		}) {
			return &corruptionClasses[i]
		}
	}

	msg := err.Error()

	for i := range corruptionClasses {
		if slices.ContainsFunc(corruptionClasses[i].patterns, func(pattern string) bool {
			return strings.Contains(msg, pattern)
		}) {
			return &corruptionClasses[i]
		}
	}

	return nil
}

// MirrorRepairObserver receives each automatic bare mirror repair.
// repository is the repository name and reason is one of the CorruptionReason constants.
type MirrorRepairObserver func(repository, reason string)

var (
	mirrorRepairObserverMu sync.RWMutex
	mirrorRepairObserver   MirrorRepairObserver = func(string, string) {}
)

// SetMirrorRepairObserver configures an observer for automatic bare mirror repairs.
// A nil observer turns reporting off.
func SetMirrorRepairObserver(observer MirrorRepairObserver) {
	mirrorRepairObserverMu.Lock()
	defer mirrorRepairObserverMu.Unlock()

	if observer == nil {
		mirrorRepairObserver = func(string, string) {}

		return
	}

	mirrorRepairObserver = observer
}

func notifyMirrorRepairObserver(repository, reason string) {
	mirrorRepairObserverMu.RLock()

	observer := mirrorRepairObserver

	mirrorRepairObserverMu.RUnlock()

	observer(repository, reason)
}
