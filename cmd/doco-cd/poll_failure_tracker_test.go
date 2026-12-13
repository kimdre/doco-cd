package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kimdre/doco-cd/internal/notification"
	"github.com/kimdre/doco-cd/internal/stages"
)

type sentPollNotification struct {
	level   notification.Level
	title   string
	message string
}

type pollRecordingSender struct {
	sent    []sentPollNotification
	sendErr error
}

func newPollRecordingSender() *pollRecordingSender {
	return &pollRecordingSender{}
}

func (s *pollRecordingSender) Send(
	level notification.Level, title, message string, _ notification.Metadata, _ ...notification.SendOption,
) error {
	if s.sendErr != nil && !errors.Is(s.sendErr, notification.ErrNotifyPartial) {
		return s.sendErr
	}

	s.sent = append(s.sent, sentPollNotification{level: level, title: title, message: message})

	return s.sendErr
}

func (s *pollRecordingSender) expectSend(t *testing.T, title string) sentPollNotification {
	t.Helper()

	if len(s.sent) == 0 {
		t.Fatalf("expected notification %q, got none", title)
	}

	got := s.sent[0]
	s.sent = s.sent[1:]

	if got.title != title {
		t.Fatalf("notification title = %q, want %q", got.title, title)
	}

	return got
}

func (s *pollRecordingSender) expectNoSend(t *testing.T) {
	t.Helper()

	if len(s.sent) > 0 {
		got := s.sent[0]
		t.Fatalf("expected no notification, got %q: %q", got.title, got.message)
	}
}

func TestPollFailureTrackerCountsAndResets(t *testing.T) {
	t.Parallel()

	tracker := newPollFailureTracker(3)

	for i, wantReached := range []bool{false, false, true, true} {
		failures, reached := tracker.recordFailure()
		if failures != i+1 || reached != wantReached {
			t.Fatalf("failure %d: got (%d, %v), want (%d, %v)", i+1, failures, reached, i+1, wantReached)
		}
	}

	tracker.markNotified()

	failures, notified := tracker.recordSuccess()
	if failures != 4 || !notified {
		t.Fatalf("recordSuccess() = (%d, %v), want (4, true)", failures, notified)
	}

	failures, notified = tracker.recordSuccess()
	if failures != 0 || notified {
		t.Fatalf("second recordSuccess() = (%d, %v), want (0, false)", failures, notified)
	}

	if failures, reached := tracker.recordFailure(); failures != 1 || reached {
		t.Fatalf("failure after reset: got (%d, %v), want (1, false)", failures, reached)
	}
}

func TestPollFailureTrackerClampsThreshold(t *testing.T) {
	t.Parallel()

	for _, threshold := range []int{-1, 0, 1} {
		tracker := newPollFailureTracker(threshold)
		if _, reached := tracker.recordFailure(); !reached {
			t.Fatalf("threshold %d: first failure must reach the threshold", threshold)
		}
	}
}

func TestPollFailureTrackerNilIsSafe(t *testing.T) {
	t.Parallel()

	var tracker *pollFailureTracker

	if got := tracker.thresholdValue(); got != 1 {
		t.Fatalf("nil thresholdValue() = %d, want 1", got)
	}

	if failures, reached := tracker.recordFailure(); failures != 1 || !reached {
		t.Fatalf("nil recordFailure() = (%d, %v), want (1, true)", failures, reached)
	}

	tracker.markNotified()

	if failures, notified := tracker.recordSuccess(); failures != 0 || notified {
		t.Fatalf("nil recordSuccess() = (%d, %v), want (0, false)", failures, notified)
	}
}

func TestPollFailureTrackerContext(t *testing.T) {
	t.Parallel()

	if pollFailureTrackerFrom(context.Background()) != nil {
		t.Fatal("expected no tracker in a plain context")
	}

	tracker := newPollFailureTracker(2)

	ctx, cancel := context.WithCancel(withPollFailureTracker(context.Background(), tracker))
	defer cancel()

	if got := pollFailureTrackerFrom(ctx); got != tracker {
		t.Fatalf("pollFailureTrackerFrom() = %p, want %p", got, tracker)
	}
}

func TestReportPollOutcomeHoldsFailureNotificationUntilThreshold(t *testing.T) {
	t.Parallel()

	sender := newPollRecordingSender()
	tracker := newPollFailureTracker(3)
	metadata := notification.Metadata{Repository: "example/repo"}
	pollErr := errors.New("dial tcp: lookup github.com: i/o timeout")

	for range 2 {
		reportPollOutcome(discardLogger(), metadata, pollErr, sender, tracker, time.Second, "next")
	}

	sender.expectNoSend(t)

	reportPollOutcome(discardLogger(), metadata, pollErr, sender, tracker, time.Second, "next")

	got := sender.expectSend(t, "Poll Job failed")
	if got.level != notification.Failure || got.message != pollErr.Error() {
		t.Fatalf("unexpected failure notification: %+v", got)
	}

	reportPollOutcome(discardLogger(), metadata, nil, sender, tracker, time.Second, "next")

	got = sender.expectSend(t, "Poll Job recovered")
	if got.level != notification.Success || got.message != "Poll job succeeded again after 3 consecutive failed runs." {
		t.Fatalf("unexpected recovery notification: %+v", got)
	}
}

func TestReportPollOutcomeSingularRecoveryMessage(t *testing.T) {
	t.Parallel()

	sender := newPollRecordingSender()
	tracker := newPollFailureTracker(1)
	metadata := notification.Metadata{Repository: "example/repo"}

	reportPollOutcome(discardLogger(), metadata, errors.New("boom"), sender, tracker, time.Second, "next")
	sender.expectSend(t, "Poll Job failed")

	reportPollOutcome(discardLogger(), metadata, nil, sender, tracker, time.Second, "next")

	got := sender.expectSend(t, "Poll Job recovered")
	if got.message != "Poll job succeeded again after 1 failed run." {
		t.Fatalf("recovery message = %q, want singular phrasing", got.message)
	}
}

func TestReportPollOutcomeSkipsRecoveryWithoutNotifiedFailure(t *testing.T) {
	t.Parallel()

	sender := newPollRecordingSender()
	tracker := newPollFailureTracker(3)
	metadata := notification.Metadata{Repository: "example/repo"}

	reportPollOutcome(discardLogger(), metadata, errors.New("boom"), sender, tracker, time.Second, "next")
	reportPollOutcome(discardLogger(), metadata, nil, sender, tracker, time.Second, "next")

	sender.expectNoSend(t)

	// The success reset the streak, so two more failures stay below the threshold.
	reportPollOutcome(discardLogger(), metadata, errors.New("boom"), sender, tracker, time.Second, "next")
	reportPollOutcome(discardLogger(), metadata, errors.New("boom"), sender, tracker, time.Second, "next")

	sender.expectNoSend(t)
}

func TestReportPollOutcomeSkipsHoldLogAndNotifiedWhenDisabled(t *testing.T) {
	t.Parallel()

	notifier, err := notification.New(notification.Config{})
	if err != nil {
		t.Fatalf("notification.New: %v", err)
	}

	var logBuf bytes.Buffer

	jobLog := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	tracker := newPollFailureTracker(2)
	metadata := notification.Metadata{Repository: "example/repo"}

	reportPollOutcome(jobLog, metadata, errors.New("boom"), notifier, tracker, time.Second, "next")

	if strings.Contains(logBuf.String(), "held back") {
		t.Fatalf("disabled notifier logged hold-back message: %s", logBuf.String())
	}

	reportPollOutcome(jobLog, metadata, errors.New("boom"), notifier, tracker, time.Second, "next")

	if tracker.notified {
		t.Fatal("disabled notifier must not mark tracker as notified")
	}
}

func TestReportPollOutcomeDoesNotMarkNotifiedWhenSendFails(t *testing.T) {
	t.Parallel()

	sender := newPollRecordingSender()
	sender.sendErr = errors.New("apprise unreachable")

	tracker := newPollFailureTracker(2)
	metadata := notification.Metadata{Repository: "example/repo"}

	reportPollOutcome(discardLogger(), metadata, errors.New("boom"), sender, tracker, time.Second, "next")
	reportPollOutcome(discardLogger(), metadata, errors.New("boom"), sender, tracker, time.Second, "next")
	sender.expectNoSend(t)

	if tracker.notified {
		t.Fatal("undelivered failure alert must not mark tracker as notified")
	}

	// Recovery after an undelivered failure must not send a dangling recovery alert.
	reportPollOutcome(discardLogger(), metadata, nil, sender, tracker, time.Second, "next")
	sender.expectNoSend(t)

	// If Apprise comes back during an ongoing outage, the next failed poll delivers the alert.
	reportPollOutcome(discardLogger(), metadata, errors.New("boom"), sender, tracker, time.Second, "next")
	reportPollOutcome(discardLogger(), metadata, errors.New("boom"), sender, tracker, time.Second, "next")
	sender.sendErr = nil
	reportPollOutcome(discardLogger(), metadata, errors.New("boom"), sender, tracker, time.Second, "next")
	sender.expectSend(t, "Poll Job failed")

	reportPollOutcome(discardLogger(), metadata, nil, sender, tracker, time.Second, "next")

	got := sender.expectSend(t, "Poll Job recovered")
	if got.message != "Poll job succeeded again after 3 consecutive failed runs." {
		t.Fatalf("recovery message = %q", got.message)
	}
}

func TestReportPollOutcomeMarksNotifiedOnPartialSend(t *testing.T) {
	t.Parallel()

	sender := newPollRecordingSender()
	sender.sendErr = fmt.Errorf("one target failed: %w", notification.ErrNotifyPartial)

	tracker := newPollFailureTracker(1)
	metadata := notification.Metadata{Repository: "example/repo"}

	reportPollOutcome(discardLogger(), metadata, errors.New("boom"), sender, tracker, time.Second, "next")
	sender.expectSend(t, "Poll Job failed")

	sender.sendErr = nil
	reportPollOutcome(discardLogger(), metadata, nil, sender, tracker, time.Second, "next")
	sender.expectSend(t, "Poll Job recovered")
}

func TestReportPollOutcomeClearsFailureSuppressionOnFailureOnlyLevel(t *testing.T) {
	t.Parallel()

	var deliveries atomic.Int32

	apprise := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		deliveries.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(apprise.Close)

	notifier, err := notification.New(notification.Config{
		APIURL:                apprise.URL,
		NotifyURLs:            "json://localhost",
		NotifyLevel:           "failure",
		FailureRepeatInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("notification.New: %v", err)
	}

	tracker := newPollFailureTracker(1)
	metadata := notification.Metadata{Repository: "example/repo"}
	pollErr := errors.New("dial tcp: i/o timeout")

	reportPollOutcome(discardLogger(), metadata, pollErr, notifier, tracker, time.Second, "next")

	if got := deliveries.Load(); got != 1 {
		t.Fatalf("deliveries after first failure = %d, want 1", got)
	}

	// Success is below NotifyLevel="failure", so no recovery message goes out,
	// yet Notifier clears the repeat-suppression entry for the poll job.
	reportPollOutcome(discardLogger(), metadata, nil, notifier, tracker, time.Second, "next")

	if got := deliveries.Load(); got != 1 {
		t.Fatalf("deliveries after recovery = %d, want 1", got)
	}

	// A second outage within the 1h repeat interval notifies right away.
	reportPollOutcome(discardLogger(), metadata, pollErr, notifier, tracker, time.Second, "next")

	if got := deliveries.Load(); got != 2 {
		t.Fatalf("deliveries after second outage = %d, want 2", got)
	}
}

func TestReportPollOutcomeNeutralOutcomesKeepFailureStreak(t *testing.T) {
	t.Parallel()

	sender := newPollRecordingSender()
	tracker := newPollFailureTracker(2)
	metadata := notification.Metadata{Repository: "example/repo"}

	reportPollOutcome(discardLogger(), metadata, errors.New("boom"), sender, tracker, time.Second, "next")

	neutral := []error{
		context.Canceled,
		&stages.SyncWindowBlockedError{Stacks: []string{"web"}, Windows: []string{"freeze"}},
		stages.DeploymentPaused(),
		&stages.RetrySuppressedError{Stacks: []stages.RetrySuppressedStack{{Name: "web", Reason: "budget_exhausted"}}},
	}
	for _, err := range neutral {
		reportPollOutcome(discardLogger(), metadata, err, sender, tracker, time.Second, "next")
	}

	sender.expectNoSend(t)

	reportPollOutcome(discardLogger(), metadata, errors.New("boom"), sender, tracker, time.Second, "next")
	sender.expectSend(t, "Poll Job failed")
}

func TestReportPollOutcomeWithoutTrackerNotifiesEveryFailure(t *testing.T) {
	t.Parallel()

	sender := newPollRecordingSender()
	metadata := notification.Metadata{Repository: "example/repo"}

	reportPollOutcome(discardLogger(), metadata, errors.New("boom"), sender, nil, time.Second, "next")
	sender.expectSend(t, "Poll Job failed")

	reportPollOutcome(discardLogger(), metadata, nil, sender, nil, time.Second, "next")
	sender.expectNoSend(t)
}

func TestReportPollOutcomeCountsStackNotifiedFailures(t *testing.T) {
	t.Parallel()

	sender := newPollRecordingSender()
	tracker := newPollFailureTracker(1)
	metadata := notification.Metadata{Repository: "example/repo"}

	reportPollOutcome(discardLogger(), metadata, notification.MarkNotified(errors.New("boom")), sender, tracker, time.Second, "next")
	sender.expectNoSend(t)

	if tracker.failures != 1 || tracker.notified {
		t.Fatalf("tracker = %+v, want one failure that is not notified", *tracker)
	}

	// The stack sent the failure, so the poll job sends no recovery either.
	reportPollOutcome(discardLogger(), metadata, nil, sender, tracker, time.Second, "next")
	sender.expectNoSend(t)
}
