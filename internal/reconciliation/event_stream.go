package reconciliation

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/logger"
)

const (
	eventStreamReconnectDelay = 5 * time.Second
	// maxRecentStreamEvents matches the number of past events the Docker daemon keeps for replay.
	maxRecentStreamEvents = 256
)

// eventStreamKey identifies a Docker event subscription. Jobs with an equal key can use the same stream.
type eventStreamKey struct {
	client      client.APIClient
	contextName string
	swarmMode   bool
	repository  string
	// eventFilters is the sorted list of event filters. It is joined because a map key must be comparable.
	eventFilters string
}

// newEventStreamKey builds the key for a subscription to the given event actions.
// The order of actions does not matter, so equal configs always get the same key.
func newEventStreamKey(apiClient client.APIClient, contextName string, swarmMode bool, repository string, actions []string) eventStreamKey {
	eventFilters := dockerEventFiltersForActions(actions, swarmMode)
	slices.Sort(eventFilters)

	return eventStreamKey{
		client:       apiClient,
		contextName:  contextName,
		swarmMode:    swarmMode,
		repository:   repository,
		eventFilters: strings.Join(eventFilters, "\n"),
	}
}

// filters returns the Docker API filters of the subscription. Swarm service events
// do not carry the doco-cd labels, so only container events are filtered by label.
func (k eventStreamKey) filters() client.Filters {
	filters := make(client.Filters)
	filters.Add("type", dockerEventTypeForMode(k.swarmMode))

	if !k.swarmMode {
		filters.Add("label", docker.DocoCDLabels.Metadata.Manager+"="+app.Name)
		filters.Add("label", docker.DocoCDLabels.Source.Name+"="+k.repository)
	}

	for eventFilter := range strings.SplitSeq(k.eventFilters, "\n") {
		filters.Add("event", eventFilter)
	}

	return filters
}

// eventSubscription is an event stream that a job needs.
type eventSubscription struct {
	key eventStreamKey
	// reusable allows the job to take over the stream of the job it replaces.
	reusable bool
}

// eventInbox queues the events of all streams of one job. Adding an event never
// blocks, so a slow event handler does not delay reading from the Docker daemon.
type eventInbox struct {
	mu     sync.Mutex
	queue  []contextualEvent
	notify chan struct{}
}

// newEventInbox returns an empty inbox.
func newEventInbox() *eventInbox {
	return &eventInbox{notify: make(chan struct{}, 1)}
}

// push adds an event and wakes up the reader. One pending notification is enough,
// because the reader empties the whole queue.
func (i *eventInbox) push(event contextualEvent) {
	i.mu.Lock()
	i.queue = append(i.queue, event)
	i.mu.Unlock()

	select {
	case i.notify <- struct{}{}:
	default:
	}
}

// drain takes one batch. New events wait for the next batch so they cannot starve due drift checks.
func (i *eventInbox) drain() []contextualEvent {
	i.mu.Lock()
	defer i.mu.Unlock()

	batch := i.queue
	i.queue = nil

	return batch
}

type recentStreamEvent struct {
	event contextualEvent
	at    time.Time
}

// eventStream reads Docker events for a sequence of jobs. It outlives a single
// job because every poll replaces the job. Without this, each poll aborts an
// open /events request, and some socket proxies then leak the connection.
type eventStream struct {
	key       eventStreamKey
	cancel    context.CancelFunc
	started   chan struct{} // closed after the first connection attempt.
	startOnce sync.Once
	done      chan struct{} // closed when the stream no longer reads events.

	mu    sync.Mutex
	log   *slog.Logger
	inbox *eventInbox // inbox of the current job, nil while no job reads events.
	// recent holds the latest events, so that a new job also gets the events
	// from just before it attached.
	recent []recentStreamEvent
	// cursor is the time from which a reconnect requests past events.
	cursor time.Time
	// requestDriftCheck schedules a check of all stacks that the stream covers.
	requestDriftCheck func()
	// missedEvents is set after a disconnection. Docker replays only a few past events, and none
	// after a daemon restart, so the stacks must be checked once the stream is connected again.
	missedEvents bool
	// Keep the first reconnect deadline even if the connection lasts less than the settle delay.
	checkDue time.Time
	// lastDriftCheck is the time of the last check that a reconnect requested.
	lastDriftCheck time.Time
}

// attach sends all further events to inbox, starting with those inside the
// safety skew. Older events are dropped, because the startup recovery of the
// job already covers them and can be their cause.
func (s *eventStream) attach(inbox *eventInbox, log *slog.Logger) {
	s.mu.Lock()
	defer s.mu.Unlock()

	since := eventStreamSince()
	s.pruneRecent(since)

	for _, recent := range s.recent {
		inbox.push(recent.event)
	}

	s.inbox = inbox
	s.log = log

	if since.After(s.cursor) {
		s.cursor = since
	}
}

// detach stops sending events to inbox. It does nothing if another job has already attached.
func (s *eventStream) detach(inbox *eventInbox) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.inbox == inbox {
		s.inbox = nil
	}
}

// deliver records an event and sends it to the current job, if there is one.
func (s *eventStream) deliver(event events.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()

	at := time.Now().UTC()

	if eventTime := dockerEventTime(event); !eventTime.IsZero() {
		if cursor := eventTime.Add(-reconciliationSinceSafetySkew); cursor.After(s.cursor) {
			s.cursor = cursor
		}

		// A replayed event is older than its arrival.
		if eventTime.Before(at) {
			at = eventTime
		}
	}

	received := contextualEvent{event: event, contextName: s.key.contextName, swarmMode: s.key.swarmMode}

	s.recent = append(s.recent, recentStreamEvent{event: received, at: at})
	s.pruneRecent(eventStreamSince())

	if s.inbox != nil {
		s.inbox.push(received)
	}
}

// pruneRecent drops recent events older than since. The caller must hold s.mu.
func (s *eventStream) pruneRecent(since time.Time) {
	s.recent = slices.DeleteFunc(s.recent, func(recent recentStreamEvent) bool {
		return recent.at.Before(since)
	})

	if excess := len(s.recent) - maxRecentStreamEvents; excess > 0 {
		s.recent = slices.Delete(s.recent, 0, excess)
	}
}

// eventStreamSince returns the oldest event time that a job attaching now must see.
// It has the same resolution as the "since" parameter of the Docker events API.
func eventStreamSince() time.Time {
	return time.Now().UTC().Add(-reconciliationSinceSafetySkew).Truncate(time.Second)
}

// logger returns the logger of the job that attached last, with the Docker context name added.
func (s *eventStream) logger() *slog.Logger {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.key.contextName == "" {
		return s.log
	}

	return s.log.With(slog.String("context", s.key.contextName))
}

// reconnectCursor returns the time from which the next connection requests past events.
func (s *eventStream) reconnectCursor() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.cursor
}

// disconnected records that the stream can miss events from now on.
func (s *eventStream) disconnected() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.missedEvents = true
}

// inheritMissedEvents continues the drift check state of a stream that s replaces.
func (s *eventStream) inheritMissedEvents(previous *eventStream) {
	ended := previous.ended()

	previous.mu.Lock()
	missedEvents, checkDue, lastDriftCheck := previous.missedEvents || ended, previous.checkDue, previous.lastDriftCheck
	previous.mu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.missedEvents = s.missedEvents || missedEvents
	if !checkDue.IsZero() && (s.checkDue.IsZero() || checkDue.Before(s.checkDue)) {
		s.checkDue = checkDue
	}

	if lastDriftCheck.After(s.lastDriftCheck) {
		s.lastDriftCheck = lastDriftCheck
	}
}

// driftCheckTimer returns a timer for the drift check after a reconnect, or nil if no events were missed.
func (s *eventStream) driftCheckTimer() *time.Timer {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.missedEvents {
		return nil
	}

	if s.checkDue.IsZero() {
		s.checkDue = time.Now().Add(driftCheckDelay)
	}

	return time.NewTimer(max(time.Until(s.checkDue), time.Until(s.lastDriftCheck.Add(driftCheckReconnectInterval))))
}

// checkMissedEvents requests the drift check after a reconnect and wakes up the current job. Without a job,
// the next one finds the request when it starts.
func (s *eventStream) checkMissedEvents() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.missedEvents = false
	s.checkDue = time.Time{}
	s.lastDriftCheck = time.Now()
	s.requestDriftCheck()
}

// signalStarted reports that the first connection attempt is complete. Later calls do nothing.
func (s *eventStream) signalStarted() {
	s.startOnce.Do(func() { close(s.started) })
}

// ended returns whether the stream has stopped for good. A new job must then open a new stream.
func (s *eventStream) ended() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// run connects to the Docker daemon, reads events, and reconnects after a disconnection.
func (s *eventStream) run(ctx context.Context) {
	defer s.signalStarted()
	defer close(s.done)
	defer func() {
		if recovered := recover(); recovered != nil {
			logger.LogRecoveredPanic(s.logger(), "docker event stream", recovered)
		}
	}()

	for ctx.Err() == nil {
		reconnect := s.readConnection(ctx)
		s.disconnected()

		if !reconnect {
			return
		}

		s.logger().Debug("docker event listener disconnected, reconnecting", slog.Duration("delay", eventStreamReconnectDelay))

		select {
		case <-ctx.Done():
			return
		case <-time.After(eventStreamReconnectDelay):
		}
	}
}

// readConnection opens one event connection and reads it until it ends.
// It returns whether the stream should reconnect.
func (s *eventStream) readConnection(ctx context.Context) bool {
	connectionCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	result := s.key.client.Events(connectionCtx, client.EventsListOptions{
		Filters: s.key.filters(),
		Since:   dockerEventsSinceValue(s.reconnectCursor()),
	})

	s.signalStarted()

	// Opening an event subscription does not prove Docker is reachable. The job probes it before repair.
	var checkDue <-chan time.Time

	if timer := s.driftCheckTimer(); timer != nil {
		defer timer.Stop()

		checkDue = timer.C
	}

	for {
		select {
		case <-ctx.Done():
			return false
		case <-checkDue:
			s.checkMissedEvents()
		case err, ok := <-result.Err:
			if !ok {
				s.logger().Debug("docker events error channel closed")
				return true
			}

			if err != nil && !errors.Is(err, context.Canceled) {
				if isFatalConnectionError(err) {
					s.logger().Error("docker event listener stopped: unrecoverable connection error", logger.ErrAttr(err))
					return false
				}

				s.logger().Error("docker event listener failed", logger.ErrAttr(err))

				return true
			}
		case event, ok := <-result.Messages:
			if !ok {
				s.logger().Debug("docker events channel closed")
				return true
			}

			s.deliver(event)
		}
	}
}

// eventStreamRegistry owns the event streams of all jobs, grouped by job registry key.
type eventStreamRegistry struct {
	mu      sync.Mutex
	wg      sync.WaitGroup
	streams map[string]map[eventStreamKey]*eventStream
	closed  bool
}

// attach connects the inbox of j to the subscribed streams. It reuses running
// streams of the previous job, opens missing ones, and closes the others.
// A job that was already replaced gets no streams.
func (r *eventStreamRegistry) attach(ctx context.Context, j *job, subscriptions []eventSubscription, inbox *eventInbox) []*eventStream {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed || j.isClosed() {
		return nil
	}

	jobKey := j.info.key()
	driftChecks := j.driftChecks
	previous := r.streams[jobKey]
	current := make(map[eventStreamKey]*eventStream, len(subscriptions))
	attached := make([]*eventStream, 0, len(subscriptions))

	for _, subscription := range subscriptions {
		stream := previous[subscription.key]

		if stream == nil || !subscription.reusable || stream.ended() {
			streamCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
			stream = &eventStream{
				key:     subscription.key,
				cancel:  cancel,
				started: make(chan struct{}),
				done:    make(chan struct{}),
				requestDriftCheck: func() {
					driftChecks.request(driftCheckTarget{
						contextName: subscription.key.contextName, swarmMode: subscription.key.swarmMode,
					}, time.Now())
				},
			}

			// The key of a replaced stream can differ, for example because the Docker client was renewed.
			for key, replaced := range r.streams[jobKey] {
				if key.contextName == subscription.key.contextName && key.swarmMode == subscription.key.swarmMode {
					stream.inheritMissedEvents(replaced)
				}
			}

			stream.attach(inbox, j.info.Logger)
			r.wg.Go(func() { stream.run(streamCtx) })
		} else {
			delete(previous, subscription.key)
			stream.attach(inbox, j.info.Logger)
		}

		current[subscription.key] = stream
		attached = append(attached, stream)
	}

	for _, stream := range previous {
		stream.cancel()
	}

	if r.streams == nil {
		r.streams = make(map[string]map[eventStreamKey]*eventStream)
	}

	r.streams[jobKey] = current

	return attached
}

// closeJob closes the streams of a job that has no successor with event listeners.
func (r *eventStreamRegistry) closeJob(jobKey string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, stream := range r.streams[jobKey] {
		stream.cancel()
	}

	delete(r.streams, jobKey)
}

// close stops all streams and waits until they no longer use their Docker clients.
func (r *eventStreamRegistry) close() {
	r.mu.Lock()
	r.closed = true

	for _, streams := range r.streams {
		for _, stream := range streams {
			stream.cancel()
		}
	}

	r.streams = nil
	r.mu.Unlock()

	r.wg.Wait()
}
