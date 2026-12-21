package notification

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kimdre/doco-cd/internal/common/id"
)

func TestSend(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		appriseURL  string
		expectedErr error
	}{
		{
			name:       "Valid Service URL",
			appriseURL: "apprise://example.test",
			// nil means success is expected
			expectedErr: nil,
		},
		{
			name:        "Invalid Service URL",
			appriseURL:  "pover://wrong@test",
			expectedErr: ErrNotifyFailed,
		},
	}

	metadata := Metadata{
		Repository: "test",
		Stack:      "test-stack",
		Revision:   "main",
		JobID:      id.New(),
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("expected POST request, got %s", r.Method)
		}

		var payload appriseRequest
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("failed to decode apprise request: %v", err)
		}

		if !strings.HasPrefix(payload.NotifyUrls, "apprise://") {
			w.WriteHeader(http.StatusFailedDependency)
			return
		}

		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			notifier, err := New(Config{
				APIURL:                server.URL,
				NotifyURLs:            tc.appriseURL,
				NotifyLevel:           "info",
				FailureRepeatInterval: DefaultFailureRepeatInterval,
			})
			if err != nil {
				t.Fatalf("failed to create notifier: %v", err)
			}

			err = notifier.Send(Info, "Test Notification", "This is a test message", metadata)
			if tc.expectedErr == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				return
			}

			if !errors.Is(err, tc.expectedErr) {
				t.Fatalf("expected error wrapping %q, got: %v", tc.expectedErr, err)
			}
		})
	}
}

func TestNewValidatesTemplates(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		config       Config
		wantSetting  string
		otherSetting string
	}{
		"invalid body template": {
			config:       Config{BodyTemplate: "{{.Missing}}"},
			wantSetting:  "APPRISE_NOTIFY_BODY_TEMPLATE",
			otherSetting: "APPRISE_NOTIFY_TITLE_TEMPLATE",
		},
		"invalid title template": {
			config:       Config{TitleTemplate: "{{.Missing}}"},
			wantSetting:  "APPRISE_NOTIFY_TITLE_TEMPLATE",
			otherSetting: "APPRISE_NOTIFY_BODY_TEMPLATE",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := New(tc.config)
			if !errors.Is(err, ErrInvalidTemplate) {
				t.Fatalf("New() error = %v, want ErrInvalidTemplate", err)
			}

			if !strings.Contains(err.Error(), tc.wantSetting) {
				t.Fatalf("New() error = %q, want it to name %s", err, tc.wantSetting)
			}

			if strings.Contains(err.Error(), tc.otherSetting) {
				t.Fatalf("New() error = %q, must not name %s", err, tc.otherSetting)
			}
		})
	}
}

// TestNotifierEnabled pins which levels Send delivers, so callers can skip building
// notifications that would be dropped.
func TestNotifierEnabled(t *testing.T) {
	t.Parallel()

	levels := []Level{Info, Success, Warning, Failure}

	testCases := []struct {
		name   string
		config Config
		want   []bool // indexed like levels
	}{
		{
			name:   "unconfigured",
			config: Config{NotifyLevel: "info"},
			want:   []bool{false, false, false, false},
		},
		{
			name:   "missing notify URLs",
			config: Config{APIURL: "http://apprise.test", NotifyLevel: "info"},
			want:   []bool{false, false, false, false},
		},
		{
			name:   "info level",
			config: Config{APIURL: "http://apprise.test", NotifyURLs: "apprise://x", NotifyLevel: "info"},
			want:   []bool{true, true, true, true},
		},
		{
			name:   "success level",
			config: Config{APIURL: "http://apprise.test", NotifyURLs: "apprise://x", NotifyLevel: "success"},
			want:   []bool{false, true, true, true},
		},
		{
			name:   "failure level",
			config: Config{APIURL: "http://apprise.test", NotifyURLs: "apprise://x", NotifyLevel: "failure"},
			want:   []bool{false, false, false, true},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			notifier, err := New(tc.config)
			if err != nil {
				t.Fatal(err)
			}

			for i, level := range levels {
				if got := notifier.Enabled(level); got != tc.want[i] {
					t.Errorf("Enabled(%s) = %v, want %v", logLevels[level], got, tc.want[i])
				}

				if got := WouldSend(notifier, level); got != tc.want[i] {
					t.Errorf("WouldSend(%s) = %v, want %v", logLevels[level], got, tc.want[i])
				}
			}
		})
	}
}

type plainSender struct{}

func (plainSender) Send(Level, string, string, Metadata, ...SendOption) error { return nil }

// TestWouldSendWithoutLevelEnabler keeps senders that cannot tell their levels
// receiving every notification, as they did before callers started checking.
func TestWouldSendWithoutLevelEnabler(t *testing.T) {
	t.Parallel()

	if !WouldSend(plainSender{}, Info) {
		t.Fatal("WouldSend() = false for a sender without Enabled, want true")
	}

	if WouldSend(nil, Failure) {
		t.Fatal("WouldSend(nil) = true, want false")
	}
}

func TestNotifierFailureStateIsIsolated(t *testing.T) {
	t.Parallel()

	first, err := New(Config{FailureRepeatInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}

	second, err := New(Config{FailureRepeatInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	key := failureKey(Metadata{Repository: "acme/repo", Stack: "app"})
	fingerprint := failureFingerprint("Deployment Failed", "pull access denied")

	if !first.shouldSendFailure(key, fingerprint, now) {
		t.Fatal("first notifier should send its initial failure")
	}

	if first.shouldSendFailure(key, fingerprint, now.Add(time.Second)) {
		t.Fatal("first notifier should suppress its unchanged failure")
	}

	if !second.shouldSendFailure(key, fingerprint, now.Add(time.Second)) {
		t.Fatal("second notifier should have independent failure state")
	}
}

func TestSendIncludesAppriseErrorDetails(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid notification type","notify_url":"discord://user:pass@discord.example/abcd"}`))
	}))
	defer server.Close()

	err := send(server.URL, "apprise://example.test", "Test Notification", "This is a test message", "info")
	if err == nil {
		t.Fatal("expected error")
	}

	got := err.Error()
	if !strings.Contains(got, "apprise request failed with status: 400 Bad Request") {
		t.Fatalf("expected status in error, got %q", got)
	}

	if !strings.Contains(got, "error: invalid notification type") {
		t.Fatalf("expected parsed error in error text, got %q", got)
	}

	if !strings.Contains(got, `"notify_url":"[REDACTED]"`) {
		t.Fatalf("expected response body to redact sensitive fields, got %q", got)
	}

	if strings.Contains(got, "discord://user:pass@discord.example/abcd") {
		t.Fatalf("expected sensitive url to be redacted, got %q", got)
	}
}

func TestSendTimesOutOnUnresponsiveApprise(t *testing.T) {
	t.Parallel()

	if appriseClient.Timeout != appriseRequestTimeout {
		t.Fatalf("Apprise client timeout = %s, want %s", appriseClient.Timeout, appriseRequestTimeout)
	}

	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		<-release
	}))

	defer server.Close()
	defer close(release)

	client := &http.Client{Timeout: 100 * time.Millisecond}
	start := time.Now()

	err := sendWithClient(client, server.URL, "apprise://example.test", "Test Notification", "This is a test message", "info")

	var urlErr *url.Error
	if !errors.As(err, &urlErr) || !urlErr.Timeout() {
		t.Fatalf("expected a timeout error, got %v", err)
	}

	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("send returned after %s, want it bounded by the client timeout", elapsed)
	}
}

func TestSendRetriesFailureAfterDeliveryError(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)

			return
		}

		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	notifier, err := New(Config{
		APIURL:                server.URL,
		NotifyURLs:            "apprise://example.test",
		NotifyLevel:           "info",
		FailureRepeatInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}

	metadata := Metadata{Repository: "acme/repo", Stack: "app"}
	if err := notifier.Send(Failure, "Deployment Failed", "pull access denied", metadata); err == nil {
		t.Fatal("first delivery should fail")
	}

	if err := notifier.Send(Failure, "Deployment Failed", "pull access denied", metadata); err != nil {
		t.Fatalf("retry delivery failed: %v", err)
	}

	if requests.Load() != 2 {
		t.Fatalf("failure delivery attempts = %d, want 2", requests.Load())
	}
}

func TestSendSuppressesFailureAfterPartialDelivery(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusFailedDependency)
	}))
	defer server.Close()

	notifier, err := New(Config{
		APIURL:                server.URL,
		NotifyURLs:            "apprise://example.test",
		NotifyLevel:           "info",
		FailureRepeatInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}

	metadata := Metadata{Repository: "acme/repo", Stack: "app"}

	err = notifier.Send(Failure, "Deployment Failed", "pull access denied", metadata)
	if !errors.Is(err, ErrNotifyPartial) {
		t.Fatalf("first delivery error = %v, want ErrNotifyPartial", err)
	}

	if err := notifier.Send(Failure, "Deployment Failed", "pull access denied", metadata); err != nil {
		t.Fatalf("repeated failure should be suppressed: %v", err)
	}

	if requests.Load() != 1 {
		t.Fatalf("failure delivery attempts = %d, want 1", requests.Load())
	}
}

func TestSendIncludesTruncatedRawAppriseResponse(t *testing.T) {
	t.Parallel()

	body := strings.Repeat("x", maxAppriseErrorResponseBodyBytes+100)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	err := send(server.URL, "apprise://example.test", "Test Notification", "This is a test message", "info")
	if err == nil {
		t.Fatal("expected error")
	}

	got := err.Error()
	if !strings.Contains(got, "(truncated)") {
		t.Fatalf("expected truncated marker in error text, got %q", got)
	}
}

func TestGetRevision(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		reference string
		commitSha string
		expected  string
	}{
		{
			name:      "Valid Revision",
			reference: "main",
			commitSha: "1234567890abcdef",
			expected:  "main (1234567890abcdef)",
		},
		{
			name:      "Empty Reference",
			reference: "",
			commitSha: "1234567890abcdef",
			expected:  "1234567890abcdef",
		},
		{
			name:      "Empty Commit SHA",
			reference: "main",
			commitSha: "",
			expected:  "main",
		},
		{
			name:      "Empty Both",
			reference: "",
			commitSha: "",
			expected:  "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			result := GetRevision(tc.reference, tc.commitSha)
			if result != tc.expected {
				t.Errorf("expected %s, got %s", tc.expected, result)
			}
		})
	}
}

// defaultBody renders the built-in notification body for a message + metadata,
// exercising the default template path (TemplateData.DefaultBody).
func defaultBody(message string, m Metadata) string {
	return TemplateData{Message: message, Metadata: m}.DefaultBody()
}

func TestDefaultBody(t *testing.T) {
	t.Parallel()

	t.Run("single-line message adds newline after first colon", func(t *testing.T) {
		t.Parallel()

		message := defaultBody("Deployment failed: timeout reached", Metadata{})
		expected := "Deployment failed: timeout reached"

		if message != expected {
			t.Errorf("expected %q, got %q", expected, message)
		}
	})

	t.Run("multi-line version message keeps inline versions", func(t *testing.T) {
		t.Parallel()

		message := defaultBody("Current Version: v0.80.0\nLatest Version: v0.80.1", Metadata{})
		expected := "Current Version: v0.80.0\nLatest Version: v0.80.1"

		if message != expected {
			t.Errorf("expected %q, got %q", expected, message)
		}
	})

	t.Run("duration is a metadata line when set, omitted when zero", func(t *testing.T) {
		t.Parallel()

		message := defaultBody("Deployment completed", Metadata{
			Repository: "acme/api",
			Duration:   12483 * time.Millisecond,
		})
		expected := "Deployment completed\n\nduration: 12.483s\nrepository: acme/api"

		if message != expected {
			t.Errorf("expected %q, got %q", expected, message)
		}

		message = defaultBody("Deployment completed", Metadata{Repository: "acme/api"})
		expected = "Deployment completed\n\nrepository: acme/api"

		if message != expected {
			t.Errorf("expected %q, got %q", expected, message)
		}
	})

	t.Run("reconciliation metadata includes event and affected actor", func(t *testing.T) {
		t.Parallel()

		message := defaultBody("Deployment triggered", Metadata{
			Repository:          "acme/api",
			Stack:               "prod",
			JobID:               "job-1",
			TraceID:             "trace-123",
			ReconciliationEvent: "unhealthy",
			AffectedActorKind:   "service",
			AffectedActorID:     "abc123def456",
			AffectedActorName:   "prod_api",
		})
		expected := "Deployment triggered\n\ncontext: default\nrepository: acme/api\nstack: prod\nreconciliation:\n  event: unhealthy\n  service_id: abc123def456\n  service_name: prod_api\n  trace_id: trace-123"

		if message != expected {
			t.Errorf("expected %q, got %q", expected, message)
		}
	})

	t.Run("named docker context is included", func(t *testing.T) {
		t.Parallel()

		message := defaultBody("Deployment completed", Metadata{
			Stack:   "prod",
			Context: "remote",
		})
		expected := "Deployment completed\n\ncontext: remote\nstack: prod"

		if message != expected {
			t.Errorf("expected %q, got %q", expected, message)
		}
	})

	t.Run("reconciliation-only metadata is nested under reconciliation", func(t *testing.T) {
		t.Parallel()

		message := defaultBody("Restart suppressed", Metadata{
			ReconciliationEvent: "unhealthy",
			AffectedActorKind:   "container",
			AffectedActorID:     "abc123",
			AffectedActorName:   "web_1",
		})
		expected := "Restart suppressed\n\nreconciliation:\n  container_id: abc123\n  container_name: web_1\n  event: unhealthy"

		if message != expected {
			t.Errorf("expected %q, got %q", expected, message)
		}
	})

	t.Run("metadata values remain unquoted", func(t *testing.T) {
		t.Parallel()

		message := defaultBody("Deploy done", Metadata{
			Repository: "acme/o'hara",
		})
		expected := "Deploy done\n\nrepository: acme/o'hara"

		if message != expected {
			t.Errorf("expected %q, got %q", expected, message)
		}
	})

	t.Run("non-reconciliation message keeps job id", func(t *testing.T) {
		t.Parallel()

		message := defaultBody("Deploy done", Metadata{
			Repository: "acme/repo",
			JobID:      "job-99",
		})
		expected := "Deploy done\n\njob_id: job-99\nrepository: acme/repo"

		if message != expected {
			t.Errorf("expected %q, got %q", expected, message)
		}
	})

	t.Run("unknown actor kind does not emit actor id or name keys", func(t *testing.T) {
		t.Parallel()

		message := defaultBody("Reconciled", Metadata{
			ReconciliationEvent: "update",
			AffectedActorKind:   "task",
			AffectedActorID:     "zzz111",
			AffectedActorName:   "ignored",
		})
		expected := "Reconciled\n\nreconciliation:\n  event: update"

		if message != expected {
			t.Errorf("expected %q, got %q", expected, message)
		}
	})
}

func TestValidateTemplate(t *testing.T) {
	t.Parallel()

	t.Run("empty template returns nil (use default)", func(t *testing.T) {
		t.Parallel()

		tmpl, err := validateTemplate("   ")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if tmpl != nil {
			t.Errorf("expected nil template, got %v", tmpl)
		}
	})

	t.Run("valid template parses", func(t *testing.T) {
		t.Parallel()

		if _, err := validateTemplate("{{.Emoji}} {{.Title}} on {{.Target}}/{{.Stack}}"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("syntax error is rejected", func(t *testing.T) {
		t.Parallel()

		if _, err := validateTemplate("{{.Stack"); !errors.Is(err, ErrInvalidTemplate) {
			t.Fatalf("expected ErrInvalidTemplate, got: %v", err)
		}
	})

	t.Run("unknown field is rejected at config time", func(t *testing.T) {
		t.Parallel()

		if _, err := validateTemplate("{{.Nonexistent}}"); !errors.Is(err, ErrInvalidTemplate) {
			t.Fatalf("expected ErrInvalidTemplate, got: %v", err)
		}
	})
}

// newRenderNotifier builds a notifier for render tests; no Apprise is contacted.
func newRenderNotifier(t *testing.T, config Config) *Notifier {
	t.Helper()

	config.APIURL, config.NotifyURLs, config.NotifyLevel = "http://apprise.invalid", "apprise://test", "info"

	notifier, err := New(config)
	if err != nil {
		t.Fatalf("failed to create notifier: %v", err)
	}

	return notifier
}

func TestRenderBodyTemplate(t *testing.T) {
	t.Parallel()

	t.Run("renders metadata fields and trims trailing newlines", func(t *testing.T) {
		t.Parallel()

		n := newRenderNotifier(t, Config{BodyTemplate: "{{.Emoji}} {{.Title}} - {{.Target}}/{{.Stack}} @ {{.Revision}}\n"})

		_, got := n.render(Success, "Deployment completed", "ignored body", Metadata{
			Target:   "prod-vm",
			Stack:    "app",
			Revision: "main (abc123)",
			JobID:    "job-1",
		})
		expected := "✅ Deployment completed - prod-vm/app @ main (abc123)"

		if got != expected {
			t.Errorf("expected %q, got %q", expected, got)
		}
	})

	t.Run("exposes reconciliation flag", func(t *testing.T) {
		t.Parallel()

		n := newRenderNotifier(t, Config{BodyTemplate: "{{if .IsReconciliation}}reconcile {{.ReconciliationEvent}}{{else}}deploy{{end}}"})

		_, got := n.render(Warning, "Service restarted", "", Metadata{ReconciliationEvent: "unhealthy"})
		if got != "reconcile unhealthy" {
			t.Errorf("expected %q, got %q", "reconcile unhealthy", got)
		}
	})

	t.Run("no body template renders the built-in body", func(t *testing.T) {
		t.Parallel()

		n := newRenderNotifier(t, Config{})

		_, got := n.render(Success, "Deployment completed", "Deploy done", Metadata{
			Repository: "acme/repo",
			JobID:      "job-99",
		})
		expected := "Deploy done\n\njob_id: job-99\nrepository: acme/repo"

		if got != expected {
			t.Errorf("expected %q, got %q", expected, got)
		}
	})

	t.Run("renders duration and changed services", func(t *testing.T) {
		t.Parallel()

		n := newRenderNotifier(t, Config{BodyTemplate: "{{.Stack}} in {{.Duration}}{{range .ChangedServices}} {{.}}{{end}}"})

		_, got := n.render(Success, "Deployment completed", "", Metadata{
			Stack:           "app",
			Duration:        1500 * time.Millisecond,
			ChangedServices: []string{"web", "worker"},
		})
		expected := "app in 1.5s web worker"

		if got != expected {
			t.Errorf("expected %q, got %q", expected, got)
		}
	})
}

func TestFailureDetailsInMessage(t *testing.T) {
	t.Parallel()

	n, err := New(Config{BodyTemplate: "{{.Message}}"})
	if err != nil {
		t.Fatal(err)
	}

	_, body := n.render(Failure, "Deployment Failed", "unhealthy", Metadata{FailureDetails: "Container: app-db-1"})
	if body != "unhealthy\n\nContainer: app-db-1" {
		t.Fatalf("unexpected notification body: %q", body)
	}
}

func TestWithoutTemplates(t *testing.T) {
	t.Parallel()

	n := newRenderNotifier(t, Config{BodyTemplate: "custom body", TitleTemplate: "custom title"})

	title, body := n.render(Info, "Ping", "hello", Metadata{}, WithoutTemplates())

	if title != "ℹ️ Ping" || body != "hello" {
		t.Errorf("got title %q and body %q, want the built-in ones", title, body)
	}
}

func TestDefaultTitle(t *testing.T) {
	t.Parallel()

	t.Run("regular title does not include reconciliation marker", func(t *testing.T) {
		t.Parallel()

		title := newTemplateData(Success, "Deployment completed", "", Metadata{}).DefaultTitle()
		expected := "✅ Deployment completed"

		if title != expected {
			t.Errorf("expected %q, got %q", expected, title)
		}
	})

	t.Run("reconciliation title includes short marker", func(t *testing.T) {
		t.Parallel()

		title := newTemplateData(Success, "Deployment completed", "", Metadata{ReconciliationEvent: "unhealthy"}).DefaultTitle()
		expected := "✅ [R] Deployment completed"

		if title != expected {
			t.Errorf("expected %q, got %q", expected, title)
		}
	})

	t.Run("whitespace reconciliation event is ignored", func(t *testing.T) {
		t.Parallel()

		title := newTemplateData(Warning, "Service restarted", "", Metadata{ReconciliationEvent: "   "}).DefaultTitle()
		expected := "⚠️ Service restarted"

		if title != expected {
			t.Errorf("expected %q, got %q", expected, title)
		}
	})
}

func TestRenderTitleTemplate(t *testing.T) {
	t.Parallel()

	t.Run("renders the configured title template", func(t *testing.T) {
		t.Parallel()

		n := newRenderNotifier(t, Config{TitleTemplate: "{{ if .Stack }}{{ .Stack }}{{ else }}{{ .DefaultTitle }}{{ end }}"})

		got, _ := n.render(Success, "Deployment completed", "done", Metadata{Stack: "app"})
		if got != "app" {
			t.Errorf("expected %q, got %q", "app", got)
		}
	})

	t.Run("trims trailing newlines from the title", func(t *testing.T) {
		t.Parallel()

		n := newRenderNotifier(t, Config{TitleTemplate: "{{.Stack}}\n"})

		got, _ := n.render(Success, "Deployment completed", "", Metadata{Stack: "app"})
		if got != "app" {
			t.Errorf("expected %q, got %q", "app", got)
		}
	})

	t.Run("exposes the built-in title", func(t *testing.T) {
		t.Parallel()

		n := newRenderNotifier(t, Config{TitleTemplate: "{{.Stack}}: {{.DefaultTitle}}"})

		got, _ := n.render(Success, "Deployment completed", "", Metadata{Stack: "app"})
		if got != "app: ✅ Deployment completed" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("execution failure falls back to the built-in title", func(t *testing.T) {
		t.Parallel()

		// Passes startup validation, fails on the empty ChangedServices at runtime.
		n := newRenderNotifier(t, Config{TitleTemplate: "{{index .ChangedServices 0}}"})

		got, _ := n.render(Success, "Deployment completed", "", Metadata{})
		if got != "✅ Deployment completed" {
			t.Errorf("got %q", got)
		}
	})
}
