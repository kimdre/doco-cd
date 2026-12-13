package main

import (
	"context"
	"fmt"
	"log/slog"

	log "github.com/kimdre/doco-cd/internal/logger"
	"github.com/kimdre/doco-cd/internal/notification"
)

// pollFailureTracker counts the consecutive failed runs of one scheduled poll
// job. It holds back the failure notification until the count reaches the
// threshold, so short outages do not cause alerts. Only the goroutine of the
// poll job uses it, so it has no lock.
type pollFailureTracker struct {
	threshold int
	failures  int
	notified  bool
}

// newPollFailureTracker returns a tracker that notifies on the threshold-th
// consecutive failure. A threshold below 1 notifies on the first failure.
func newPollFailureTracker(threshold int) *pollFailureTracker {
	return &pollFailureTracker{threshold: max(threshold, 1)}
}

type pollFailureTrackerKey struct{}

// withPollFailureTracker attaches tracker to ctx. Only scheduled poll runs
// carry a tracker. Manual and bootstrap runs have none, so they notify on
// every failure.
func withPollFailureTracker(ctx context.Context, tracker *pollFailureTracker) context.Context {
	return context.WithValue(ctx, pollFailureTrackerKey{}, tracker)
}

// pollFailureTrackerFrom returns the tracker of ctx, or nil if ctx has none.
func pollFailureTrackerFrom(ctx context.Context) *pollFailureTracker {
	tracker, _ := ctx.Value(pollFailureTrackerKey{}).(*pollFailureTracker)

	return tracker
}

// thresholdValue returns the failure threshold of t, or 1 when t is nil.
func (t *pollFailureTracker) thresholdValue() int {
	if t == nil {
		return 1
	}

	return t.threshold
}

// recordFailure counts a failed run. It reports the current count and whether
// the count reached the threshold. A nil tracker always reaches it.
func (t *pollFailureTracker) recordFailure() (failures int, reached bool) {
	if t == nil {
		return 1, true
	}

	t.failures++

	return t.failures, t.failures >= t.threshold
}

// markNotified records that a failure notification of the current failure
// streak went to the notifier.
func (t *pollFailureTracker) markNotified() {
	if t != nil {
		t.notified = true
	}
}

// recordSuccess resets the tracker after a successful run. It reports the
// number of failures before this run and whether one of them was notified.
func (t *pollFailureTracker) recordSuccess() (failures int, notified bool) {
	if t == nil {
		return 0, false
	}

	failures, notified = t.failures, t.notified
	t.failures, t.notified = 0, false

	return failures, notified
}

// sendPollNotification sends a poll notification on the caller's goroutine and
// logs any error or recovered panic. Keeping sends synchronous preserves the
// order between failure and recovery alerts and lets pollError check delivery.
func sendPollNotification(
	jobLog *slog.Logger, notifier notification.Sender,
	level notification.Level, title, message string, metadata notification.Metadata, panicContext string,
) (sendErr error) {
	defer func() {
		if r := recover(); r != nil {
			log.LogRecoveredPanic(jobLog, panicContext, r)

			sendErr = fmt.Errorf("panic while sending notification: %v", r)
		}
	}()

	sendErr = notifier.Send(level, title, message, metadata)
	if sendErr != nil {
		jobLog.Error("failed to send notification", log.ErrAttr(sendErr))
	}

	return sendErr
}

// pollRecovered sends a recovery notification when a failure of the streak
// that just ended was notified. It calls Send even when success notifications
// are filtered out by notify level, so Notifier clears repeat-failure state.
func pollRecovered(jobLog *slog.Logger, metadata notification.Metadata, notifier notification.Sender, tracker *pollFailureTracker) {
	failures, notified := tracker.recordSuccess()
	if !notified || notifier == nil {
		return
	}

	message := "Poll job succeeded again after 1 failed run."
	if failures != 1 {
		message = fmt.Sprintf("Poll job succeeded again after %d consecutive failed runs.", failures)
	}

	_ = sendPollNotification(jobLog, notifier, notification.Success, "Poll Job recovered", message, metadata, "poll recovery notification")
}
