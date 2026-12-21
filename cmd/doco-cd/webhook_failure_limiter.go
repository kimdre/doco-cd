package main

import (
	"sync"
	"time"
)

const maxWebhookClients = 4096

type webhookFailureWindow struct {
	ip      string
	expires time.Time
	count   int
}

// Windows expire in insertion order. Blocked requests do not extend the window.
type webhookFailureLimiter struct {
	mu      sync.Mutex
	clients map[string]*webhookFailureWindow
	windows []*webhookFailureWindow
}

func (l *webhookFailureLimiter) retryAfter(ip string, limit int) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()

	if window := l.clients[ip]; window != nil && window.count >= limit {
		return max(0, time.Until(window.expires))
	}

	return 0
}

func (l *webhookFailureLimiter) record(ip string, duration time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.clients == nil {
		l.clients = make(map[string]*webhookFailureWindow)
	}

	now := time.Now()
	if window := l.clients[ip]; window != nil && now.Before(window.expires) {
		window.count++

		return
	}

	for len(l.windows) > 0 && (len(l.windows) >= maxWebhookClients || !now.Before(l.windows[0].expires)) {
		delete(l.clients, l.windows[0].ip)
		l.windows[0] = nil
		l.windows = l.windows[1:]
	}

	window := &webhookFailureWindow{ip: ip, expires: now.Add(duration), count: 1}
	l.clients[ip] = window
	l.windows = append(l.windows, window)
}
