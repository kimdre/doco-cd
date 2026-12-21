package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/kimdre/doco-cd/internal/common/id"

	"github.com/kimdre/doco-cd/internal/commitstatus"
	"github.com/kimdre/doco-cd/internal/common/types/set"
	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/config/poll"
	"github.com/kimdre/doco-cd/internal/controlplane"
	"github.com/kimdre/doco-cd/internal/docker"

	"github.com/kimdre/doco-cd/internal/notification"
	restAPI "github.com/kimdre/doco-cd/internal/restapi"
	"github.com/kimdre/doco-cd/internal/secretprovider"
	"github.com/kimdre/doco-cd/internal/selfupdate"
	"github.com/kimdre/doco-cd/internal/source"
	"github.com/kimdre/doco-cd/internal/stages"

	"github.com/kimdre/doco-cd/internal/git"
	"github.com/kimdre/doco-cd/internal/logger"
	"github.com/kimdre/doco-cd/internal/prometheus"
	"github.com/kimdre/doco-cd/internal/webhook"
)

// normalizeSourceURLRewriteKey normalizes the source URL rewrite key
// by trimming whitespace and converting it to lowercase.
func normalizeSourceURLRewriteKey(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

// resolveWebhookGitCloneURL checks if there is a configured clone URL override for the given webhook payload and
// returns the resolved clone URL along with a boolean indicating whether an override was applied.
func resolveWebhookGitCloneURL(payload webhook.ParsedPayload, appConfig *app.Config) (string, bool) {
	defaultURL := config.NormalizeGitURL(payload.CloneURL)
	if appConfig == nil || len(appConfig.SourceURLRewrites) == 0 {
		return defaultURL, false
	}

	rewritten, applied := rewriteSourceURL(defaultURL, appConfig.SourceURLRewrites)

	return config.NormalizeGitURL(rewritten), applied
}

// isWebhookGitCloneURLAllowed prevents an authenticated webhook payload from
// directly selecting an arbitrary local repository. Local URLs must come from
// an operator-configured source URL rewrite.
func isWebhookGitCloneURLAllowed(url string, rewriteApplied bool) bool {
	return rewriteApplied || !git.IsLocalFile(url)
}

// rewriteSourceURL applies the configured source URL rewrites to the given source URL and
// returns the rewritten URL along with a boolean indicating whether a rewrite was applied.
func rewriteSourceURL(sourceURL string, rewrites map[string]string) (string, bool) {
	sourceURL = strings.TrimSpace(sourceURL)
	if sourceURL == "" || len(rewrites) == 0 {
		return sourceURL, false
	}

	keys := make([]string, 0, len(rewrites))
	for key := range rewrites {
		normalizedKey := normalizeSourceURLRewriteKey(key)
		if normalizedKey == "" {
			continue
		}

		keys = append(keys, normalizedKey)
	}

	sort.Slice(keys, func(i, j int) bool {
		return len(keys[i]) > len(keys[j])
	})

	for _, key := range keys {
		target := strings.TrimSpace(rewrites[key])
		if target == "" {
			continue
		}

		if strings.HasPrefix(sourceURL, key) {
			return target + sourceURL[len(key):], true
		}

		if rewrittenURL, ok := rewriteGitURLHost(sourceURL, key, target); ok {
			return rewrittenURL, true
		}
	}

	return sourceURL, false
}

// rewriteGitURLHost rewrites the host in the given Git URL if it matches the specified matchHost,
// replacing it with the target host.
func rewriteGitURLHost(sourceURL, matchHost, target string) (string, bool) {
	if rewrittenURL, ok := rewriteHostInStandardURL(sourceURL, matchHost, target); ok {
		return rewrittenURL, true
	}

	return rewriteHostInSCPURL(sourceURL, matchHost, target)
}

// rewriteHostInStandardURL rewrites the host in a standard URL (e.g., "https://example.com/repo.git")
// if it matches the specified matchHost,.
func rewriteHostInStandardURL(sourceURL, matchHost, target string) (string, bool) {
	u, err := url.Parse(sourceURL)
	if err != nil || u.Host == "" {
		return "", false
	}

	if !hostsMatch(u.Hostname(), u.Host, matchHost) {
		return "", false
	}

	if replacementURL, repErr := url.Parse(target); repErr == nil && replacementURL.Host != "" {
		if replacementURL.Scheme != "" {
			u.Scheme = replacementURL.Scheme
		}

		if replacementURL.User != nil {
			u.User = replacementURL.User
		}

		u.Host = replacementURL.Host

		return u.String(), true
	}

	u.Host = target

	return u.String(), true
}

func redactURLUserinfo(value string) string {
	u, err := url.Parse(value)
	if err != nil || u.Host == "" {
		return "[REDACTED_URL]"
	}

	u.User = nil

	return u.String()
}

// rewriteHostInSCPURL rewrites the host in an SCP-style Git URL (e.g., "git@github.com:user/repo.git")
// if it matches the specified matchHost, replacing it with the target host.
func rewriteHostInSCPURL(sourceURL, matchHost, target string) (string, bool) {
	if strings.Contains(sourceURL, "://") {
		return "", false
	}

	at := strings.Index(sourceURL, "@")

	colon := strings.Index(sourceURL, ":")
	if at <= 0 || colon <= at+1 {
		return "", false
	}

	user := sourceURL[:at]
	host := sourceURL[at+1 : colon]

	repoPath := sourceURL[colon+1:]
	if repoPath == "" || !hostsMatch(host, host, matchHost) {
		return "", false
	}

	targetHost := target
	targetUser := user

	if replacementURL, err := url.Parse(target); err == nil && replacementURL.Host != "" {
		targetHost = replacementURL.Host
		if replacementURL.User != nil {
			targetUser = replacementURL.User.Username()
		}
	} else if strings.Contains(target, "@") {
		parts := strings.SplitN(target, "@", 2)
		if strings.TrimSpace(parts[0]) != "" {
			targetUser = strings.TrimSpace(parts[0])
		}

		targetHost = strings.TrimSpace(parts[1])
	}

	if targetHost == "" {
		return "", false
	}

	return fmt.Sprintf("%s@%s:%s", targetUser, targetHost, repoPath), true
}

// hostsMatch checks if the given hostname or host with port matches the specified rule,
// considering normalization and potential port differences.
func hostsMatch(hostname, hostWithPort, rule string) bool {
	rule = normalizeSourceURLRewriteKey(rule)
	if rule == "" || strings.ContainsAny(rule, "/@") {
		return false
	}

	normalizedHostname := normalizeSourceURLRewriteKey(hostname)
	normalizedHostWithPort := normalizeSourceURLRewriteKey(hostWithPort)

	if strings.Contains(rule, ":") {
		return normalizedHostWithPort == rule
	}

	return normalizedHostname == rule
}

// shouldUsePayloadSSHURL determines whether to use the SSH URL from the webhook payload for cloning,
// based on whether a clone URL override was applied and the presence of an SSH private key in the resolved auth config.
func shouldUsePayloadSSHURL(overrideApplied bool, payloadSSHURL string, resolved git.ResolvedAuthConfig) bool {
	if overrideApplied {
		return false
	}

	return strings.TrimSpace(payloadSSHURL) != "" && resolved.SSHPrivateKey != ""
}

// matchingInlineWebhookDeployments returns inline deployments whose poll source, reference, and target match the webhook.
func matchingInlineWebhookDeployments(
	appConfig *app.Config,
	payload webhook.ParsedPayload,
	sourceRef string,
	customTarget string,
) []*deploy.Config {
	if appConfig == nil {
		return nil
	}

	webhookIdentities := gitSourceIdentities(payload.CloneURL, sourceRef)
	if len(webhookIdentities) == 0 {
		return nil
	}

	customTarget = strings.TrimSpace(customTarget)

	var deployments []*deploy.Config

	for i := range appConfig.PollConfig {
		pollConfig := &appConfig.PollConfig[i]
		if config.NormalizeSourceType(pollConfig.Source) != config.SourceTypeGit ||
			len(pollConfig.Deployments) == 0 ||
			strings.TrimSpace(pollConfig.CustomTarget) != customTarget ||
			!referencesMatch(pollConfig.Reference, payload.Ref) {
			continue
		}

		rewrittenSource, _ := rewriteSourceURL(pollConfig.SourceUrl, appConfig.SourceURLRewrites)
		if !identitySetsOverlap(webhookIdentities, gitSourceIdentities(pollConfig.SourceUrl, rewrittenSource)) {
			continue
		}

		deployments = append(deployments, pollConfig.Deployments...)
	}

	return deployments
}

// gitSourceIdentities returns stable repository identities for Git source URLs.
func gitSourceIdentities(sourceURLs ...string) set.Set[string] {
	identities := set.New[string]()

	for _, sourceURL := range sourceURLs {
		if identity := git.GetRepoName(config.NormalizeGitURL(sourceURL)); identity != "" && identity != "." {
			identities.Add(identity)
		}
	}

	return identities
}

// identitySetsOverlap reports whether two repository identity sets intersect.
func identitySetsOverlap(left, right set.Set[string]) bool {
	return left.Intersects(right)
}

// referencesMatch reports whether configured and webhook references identify the same branch or tag.
func referencesMatch(configured, webhookRef string) bool {
	return canonicalWebhookReference(configured) == canonicalWebhookReference(webhookRef)
}

// canonicalWebhookReference normalizes a ref while retaining its branch, tag, or other-ref type.
func canonicalWebhookReference(reference string) string {
	reference = strings.TrimSpace(reference)

	switch {
	case strings.HasPrefix(reference, git.BranchPrefix):
		return "branch:" + strings.TrimPrefix(reference, git.BranchPrefix)
	case strings.HasPrefix(reference, git.TagPrefix):
		return "tag:" + strings.TrimPrefix(reference, git.TagPrefix)
	case strings.HasPrefix(reference, "refs/"):
		return "ref:" + reference
	default:
		return "branch:" + reference
	}
}

// repositoryNameFromWebhookPayload extracts the repository name from the webhook payload,
// prioritizing the full name, then the clone URL, and finally the artifact. If none are available, it returns "unknown".
func repositoryNameFromWebhookPayload(payload webhook.ParsedPayload) string {
	if payload.FullName != "" {
		return payload.FullName
	}

	if payload.CloneURL != "" {
		return git.GetRepoName(payload.CloneURL)
	}

	if payload.Artifact != "" {
		return payload.Artifact
	}

	return "unknown"
}

// postSkippedWebhookCommitStatus reports a webhook run skipped with
// skipErr, explaining the reason for each stack if known.
func postSkippedWebhookCommitStatus(ctx context.Context, appConfig *app.Config, log *slog.Logger, payload webhook.ParsedPayload, customTarget string, skipErr error) {
	if appConfig == nil || errors.Is(skipErr, stages.ErrRetrySuppressed) {
		return
	}

	sourceURL, _ := resolveWebhookGitCloneURL(payload, appConfig)
	if sourceURL == "" {
		sourceURL = payload.WebURL
	}

	req, ok := commitstatus.ResolveRequest(log, commitstatus.RequestParams{
		Enabled:          appConfig.GitCommitStatus,
		SourceIsGit:      payload.Source == webhook.PayloadSourceGit,
		SourceURL:        sourceURL,
		CommitSHA:        payload.CommitSHAString(),
		PayloadWebURL:    payload.WebURL,
		PayloadFullName:  payload.FullName,
		ProviderOverride: appConfig.GitScmProvider,
		APIBaseURL:       string(appConfig.GitScmApiUrl),
		ContextName:      commitstatus.ContextForRun(customTarget),
	})
	if !ok {
		return
	}

	if err := req.Post(ctx, commitstatus.Status{
		State:       commitstatus.StateSuccess,
		Outcome:     commitstatus.OutcomeSkipped,
		Description: stages.SkippedCommitStatusDescription(skipErr),
		Summary:     stages.SkippedCommitStatusSummary(skipErr, payload.Ref, payload.CommitSHAString()),
	}); err != nil {
		log.Warn("failed to post skipped webhook commit status", slog.String("error", err.Error()))
	}
}

type orchestrationHandler struct {
	appConfig        *app.Config // Application configuration
	controlPlaneRuns *controlplane.Runs
	contexts         *docker.ContextRegistry
	log              *logger.Logger // Logger for logging messages
	secretProvider   secretprovider.SecretProvider
	deployment       *controlplane.Deployment
	notifier         notification.Sender
	testName         string // Overwrites the deployConfig.Name to make test deployments unique and prevent conflicts between tests when running in parallel. Not used in production.
}

var errWebhookDeploymentPanicked = errors.New("webhook deployment panicked")

func reportHealthFailure(
	w http.ResponseWriter,
	log *slog.Logger,
	jobID string,
	failureType error,
	cause error,
	notifier notification.Sender,
) {
	onError(w, log, failureType.Error(), cause.Error(), http.StatusServiceUnavailable, notification.Metadata{
		JobID:      jobID,
		Repository: "healthcheck",
		Stack:      "",
		Revision:   "",
	}, cause, notifier)
}

// onError handles errors by logging them, sending a JSON error response, and sending a notification.
// cause is the error behind the response: when a failure notification was already
// sent for it deeper down, the HTTP response and the log stay the same and only
// the second notification is dropped.
func onError(w http.ResponseWriter, log *slog.Logger, errMsg string, details any, statusCode int, metadata notification.Metadata, cause error, notifier notification.Sender) {
	prometheus.WebhookErrorsTotal.WithLabelValues(metadata.Repository).Inc()
	log.Error(errMsg) // #nosec G706 -- the JSON log handler escapes the message.
	restAPI.JSONError(w,
		errMsg,
		details,
		metadata.JobID,
		statusCode)

	if _, ok := details.(error); ok {
		details = fmt.Sprintf("%v", details)
	}

	if details != "" {
		errMsg = fmt.Sprintf("%s\n%s", errMsg, details)
	}

	if notification.WasNotified(cause) {
		return
	}

	if notifier == nil {
		return
	}

	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.LogRecoveredPanic(log, "webhook error notification", r)
			}
		}()

		err := notifier.Send(notification.Failure, "Deployment Failed", errMsg, metadata)
		if err != nil {
			log.Error("failed to send notification", logger.ErrAttr(err))
		}
	}()
}

// handleEvent executes the deployment process for a given webhook event.
func handleEvent(ctx context.Context, jobLog *slog.Logger, w http.ResponseWriter, appConfig *app.Config,
	payload webhook.ParsedPayload, customTarget string, metadata notification.Metadata,
	testName string, deployment *controlplane.Deployment, notifier notification.Sender,
) (controlplane.RunResult, error) {
	startTime := time.Now()

	repoName := repositoryNameFromWebhookPayload(payload)

	if payload.Source != webhook.PayloadSourceOCI && payload.Ref == "" {
		msg := "no reference provided in webhook payload, skipping event"
		jobLog.Warn(msg)
		restAPI.JSONError(w, msg, msg, metadata.JobID, http.StatusBadRequest)

		return controlplane.SkippedRun(msg), nil
	}

	sourceType := config.SourceTypeGit

	var sourceRef string

	cloneURLOverrideApplied := false

	if payload.Source == webhook.PayloadSourceOCI {
		sourceType = config.SourceTypeOCI
		sourceRef = payload.Artifact
	} else {
		sourceRef, cloneURLOverrideApplied = resolveWebhookGitCloneURL(payload, appConfig)
		if !isWebhookGitCloneURLAllowed(sourceRef, cloneURLOverrideApplied) {
			err := errors.New("local filesystem Git URLs in webhook payloads require a configured source URL rewrite")
			onError(w, jobLog.With(logger.ErrAttr(err)), "webhook clone URL is not allowed", err, http.StatusForbidden, metadata, err, notifier)

			return controlplane.FailedRun(err.Error()), nil
		}

		if cloneURLOverrideApplied {
			jobLog.Debug("using configured webhook clone URL override", slog.String("clone_url", redactURLUserinfo(sourceRef)))
		}
	}

	entity := source.EntityLabel(sourceType)

	logValue := repoName
	if sourceType == config.SourceTypeOCI {
		logValue = sourceRef
	}

	jobLog = jobLog.With(slog.String(entity, logValue))

	if customTarget != "" {
		jobLog = jobLog.With(slog.String("target", customTarget))
	}

	jobLog.Info("received new "+entity+" job",
		slog.Group("trigger",
			slog.String("commit", payload.RevisionString()), slog.String("ref", payload.Ref),
			slog.String("event", string(stages.JobTriggerWebhook))))

	// Only attempt SSH clone when URL-specific credentials include an SSH private key.
	// If a clone URL override is configured, do not switch back to the payload SSH URL.
	resolvedSSH := git.ResolveAuthConfig(payload.SSHUrl, appConfig.SSHPrivateKey, appConfig.SSHPrivateKeyPassphrase)
	if sourceType == config.SourceTypeGit && shouldUsePayloadSSHURL(cloneURLOverrideApplied, payload.SSHUrl, resolvedSSH) {
		sshAuth, authErr := git.GetAuthMethod(payload.SSHUrl, appConfig.SSHPrivateKey, appConfig.SSHPrivateKeyPassphrase)
		if authErr != nil {
			onError(w, jobLog.With(logger.ErrAttr(authErr)), "failed to resolve SSH auth method", authErr.Error(), http.StatusInternalServerError, metadata, authErr, notifier)

			return controlplane.FailedRun("failed to resolve SSH auth method: " + authErr.Error()), nil
		}

		if sshAuth != nil {
			sourceRef = payload.SSHUrl
		}
	}

	deployErr := deployment.Deploy(ctx, controlplane.DeploymentRequest{
		Logger:       jobLog,
		JobTrigger:   stages.JobTriggerWebhook,
		SourceType:   sourceType,
		SourceRef:    sourceRef,
		Ref:          payload.Ref,
		Private:      payload.Private,
		Metadata:     metadata,
		CustomTarget: customTarget,
		TestName:     testName,
		PollConfig:   poll.Config{},
		Deployments:  matchingInlineWebhookDeployments(appConfig, payload, sourceRef, customTarget),
		Payload:      payload,
	})
	if errors.Is(deployErr, stages.ErrRetrySuppressed) {
		msg := deployErr.Error()
		jobLog.Debug("deployment skipped by retry policy", slog.String("reason", msg))
		restAPI.JSONResponse(w, msg, metadata.JobID, http.StatusAccepted)

		return controlplane.SkippedRun(msg), nil
	}

	// Deferred stacks already posted their own pending commit status, which a
	// generic "Skipped" success status would contradict.
	if blocked, ok := errors.AsType[*stages.SyncWindowBlockedError](deployErr); ok {
		msg := syncWindowDeferredMessage(blocked)
		elapsedTime := time.Since(startTime)
		jobLog.Info(msg,
			slog.Any("stacks", blocked.Stacks),
			slog.Any("sync_windows", blocked.Windows),
			slog.String("elapsed_time", elapsedTime.Truncate(time.Millisecond).String()))
		restAPI.JSONResponse(w, msg, metadata.JobID, http.StatusAccepted)

		return controlplane.SkippedRun(blocked.Error()), nil
	}

	if errors.Is(deployErr, stages.ErrSkipDeployment) {
		postSkippedWebhookCommitStatus(ctx, appConfig, jobLog, payload, customTarget, deployErr)
	}

	if errors.Is(deployErr, stages.ErrWebhookFilterMismatch) {
		msg := "deployment skipped, webhook filter did not match"
		elapsedTime := time.Since(startTime)
		jobLog.Info(msg, slog.String("elapsed_time", elapsedTime.Truncate(time.Millisecond).String()))
		restAPI.JSONResponse(w, msg, metadata.JobID, http.StatusAccepted)

		return controlplane.SkippedRun(msg), nil
	}

	if errors.Is(deployErr, stages.ErrSkipDeployment) {
		msg := "deployment skipped"
		if errors.Is(deployErr, stages.ErrDeploymentPaused) {
			msg = deployErr.Error()
		}

		elapsedTime := time.Since(startTime)
		jobLog.Info(msg, slog.String("elapsed_time", elapsedTime.Truncate(time.Millisecond).String()))
		restAPI.JSONResponse(w, msg, metadata.JobID, http.StatusAccepted)

		return controlplane.SkippedRun(msg), nil
	}

	// The successor reports the result once it has proven itself healthy,
	// so this run is neither a success nor a failure.
	if errors.Is(deployErr, selfupdate.ErrHandover) {
		msg := "self-update handover in progress"
		elapsedTime := time.Since(startTime)
		jobLog.Info(msg, slog.String("elapsed_time", elapsedTime.Truncate(time.Millisecond).String()))
		restAPI.JSONResponse(w, msg, metadata.JobID, http.StatusAccepted)

		return controlplane.SkippedRun(msg), nil
	}

	if deployErr != nil {
		if controlplane.IsLifecycleCancellation(deployErr) {
			return controlplane.FailedRun(deployErr.Error()), deployErr
		}

		// In synchronous mode we should return an error to the caller
		// For async mode, w is noopResponseWriter and JSONError is a no-op
		if de, ok := errors.AsType[controlplane.DeploymentError](deployErr); ok {
			onError(w, jobLog.With(logger.ErrAttr(de.Cause)), de.Response.Error(), de.Cause.Error(), de.HTTPStatusCode, metadata, de.Cause, notifier)

			return controlplane.FailedRun(de.Error()), nil
		}

		onError(w, jobLog.With(logger.ErrAttr(deployErr)), "deployment failed", deployErr.Error(), http.StatusInternalServerError, metadata, deployErr, notifier)

		return controlplane.FailedRun(deployErr.Error()), nil
	}

	msg := "job completed successfully"
	elapsedTime := time.Since(startTime)
	jobLog.Info(msg, slog.String("elapsed_time", elapsedTime.Truncate(time.Millisecond).String()))
	restAPI.JSONResponse(w, msg, metadata.JobID, http.StatusCreated)

	prometheus.WebhookRequestsTotal.WithLabelValues(repoName).Inc()
	prometheus.WebhookDuration.WithLabelValues(repoName).Observe(elapsedTime.Seconds())

	return controlplane.SucceededRun(msg), nil
}

// syncWindowDeferredMessage returns the webhook response message of a
// deployment deferred by sync windows.
func syncWindowDeferredMessage(blocked *stages.SyncWindowBlockedError) string {
	msg := "deployment deferred by sync window"
	if !blocked.NextOpen.IsZero() {
		msg += " until " + blocked.NextOpen.Format(time.RFC3339)
	}

	return msg
}

// WebhookHandler handles incoming webhook requests.
func (h *orchestrationHandler) WebhookHandler(w http.ResponseWriter, r *http.Request) {
	customTarget := r.PathValue("customTarget")

	// Add a job id to the context to track deployments in the logs
	jobID := id.New()

	jobLog := h.log.With(slog.String("job_id", jobID))

	jobLog.Debug("received webhook event")

	// If wait=false (default), return immediately and run the deployment in the background.
	// If wait=true, run the deployment synchronously and return when it's completed.
	wait := false
	if v := r.URL.Query().Get("wait"); v != "" {
		// Only treat explicit "true" as synchronous. Everything else (including invalid) is async.
		wait = strings.EqualFold(v, "true") || v == "1"
	}

	metadata := notification.Metadata{
		JobID:                     jobID,
		Repository:                "unknown", // Will be updated later if we can parse the payload
		Stack:                     "",
		Target:                    strings.TrimSpace(customTarget),
		Revision:                  "",
		DeploymentTargetObserver:  h.controlPlaneRuns.DeploymentTargetObserver(jobID),
		DeploymentFailureObserver: h.controlPlaneRuns.DeploymentFailureObserver(jobID),
	}
	h.controlPlaneRuns.Accept(jobID, controlplane.RunTriggerWebhook, controlplane.RunMetadata{
		Repository: metadata.Repository,
		Target:     customTarget,
		Revision:   metadata.Revision,
	})

	if wait {
		h.controlPlaneRuns.MarkRunning(jobID)
	}

	// Limit the request body size
	r.Body = http.MaxBytesReader(w, r.Body, h.appConfig.MaxPayloadSize)

	provider, payload, err := webhook.Parse(r, h.appConfig.WebhookSecret, h.appConfig.GitLabWebhookSigningKey)
	if err != nil {
		var (
			statusCode int
			errMsg     string
		)

		switch {
		case errors.Is(err, webhook.ErrHMACVerificationFailed):
			errMsg = webhook.ErrIncorrectSecretKey.Error()
			statusCode = http.StatusUnauthorized
		case errors.Is(err, webhook.ErrGitlabTokenVerificationFailed):
			errMsg = webhook.ErrGitlabTokenVerificationFailed.Error()
			statusCode = http.StatusUnauthorized
		case errors.Is(err, webhook.ErrMissingSecurityHeader):
			errMsg = webhook.ErrMissingSecurityHeader.Error()
			statusCode = http.StatusBadRequest
		case errors.Is(err, webhook.ErrParsingPayload):
			errMsg = webhook.ErrParsingPayload.Error()
			statusCode = http.StatusInternalServerError
		case errors.Is(err, webhook.ErrInvalidHTTPMethod):
			errMsg = webhook.ErrInvalidHTTPMethod.Error()
			statusCode = http.StatusMethodNotAllowed
		default:
			errMsg = webhook.ErrParsingPayload.Error()
			statusCode = http.StatusInternalServerError
		}

		if repositoryName := repositoryNameFromWebhookPayload(payload); repositoryName != "unknown" {
			metadata.Repository = repositoryName

			metadata.Revision = notification.GetRevision(payload.Ref, payload.RevisionString())
			h.controlPlaneRuns.SetMetadata(jobID, controlplane.RunMetadata{
				Repository: metadata.Repository,
				Target:     customTarget,
				Revision:   metadata.Revision,
			})
		}

		onError(w, jobLog.With(slog.String("ip", h.requestIP(r)), logger.ErrAttr(err)), errMsg, err.Error(), statusCode, metadata, err, h.notifier)
		h.controlPlaneRuns.MarkFailed(jobID, errMsg+": "+err.Error())

		return
	}

	if deletionEvent, eErr := webhook.IsBranchOrTagDeletionEvent(r, payload, provider); eErr == nil && deletionEvent {
		errMsg := "branch or tag deletion event received, skipping webhook event"
		jobLog.Info(errMsg)
		restAPI.JSONResponse(w, errMsg, jobID, http.StatusAccepted)
		h.controlPlaneRuns.SetMetadata(jobID, controlplane.RunMetadata{
			Repository: repositoryNameFromWebhookPayload(payload),
			Target:     customTarget,
			Revision:   notification.GetRevision(payload.Ref, payload.RevisionString()),
		})
		h.controlPlaneRuns.MarkSkipped(jobID, errMsg)

		return
	} else if eErr != nil {
		errMsg := "failed to check if event is branch or tag deletion"
		jobLog.Error(errMsg, logger.ErrAttr(eErr))
		restAPI.JSONError(w, errMsg, eErr.Error(), jobID, http.StatusInternalServerError)
		h.controlPlaneRuns.MarkFailed(jobID, errMsg+": "+eErr.Error())

		return
	}

	if metadata.Repository == "" || metadata.Repository == "unknown" {
		metadata.Repository = repositoryNameFromWebhookPayload(payload)
		metadata.Revision = notification.GetRevision(payload.Ref, payload.RevisionString())
	}

	h.controlPlaneRuns.SetMetadata(jobID, controlplane.RunMetadata{
		Repository: metadata.Repository,
		Target:     customTarget,
		Revision:   metadata.Revision,
	})

	// No repository-wide lock is taken here:
	// source preparation is keyed per-revision (internal/source.Prepare/MarkInFlight) and the actual deployment is
	// keyed per-stack before deployment admission. Unrelated stacks and revisions can run concurrently.
	handleFn := func(ctx context.Context, w http.ResponseWriter) (controlplane.RunResult, error) {
		return handleEvent(ctx, jobLog, w, h.appConfig, payload, customTarget, metadata, h.testName, h.deployment, h.notifier)
	}

	mode := controlplane.RunAsynchronous
	if wait {
		mode = controlplane.RunSynchronousDetached
	}

	err = h.controlPlaneRuns.Execute(r.Context(), jobID, controlplane.RunExecution{
		Mode:         mode,
		PanicContext: "webhook deployment",
		PanicError:   errWebhookDeploymentPanicked,
	}, func(ctx context.Context) (controlplane.RunResult, error) {
		if wait {
			return handleFn(ctx, w)
		}

		return handleFn(ctx, noopResponseWriter{})
	})
	if err != nil {
		if wait {
			switch {
			case errors.Is(err, errWebhookDeploymentPanicked):
				restAPI.JSONError(w, err.Error(), "", jobID, http.StatusInternalServerError)
			case controlplane.IsLifecycleCancellation(err):
				restAPI.JSONError(w, err.Error(), "", jobID, http.StatusServiceUnavailable)
			}
		} else {
			restAPI.JSONError(w, err.Error(), "", jobID, http.StatusServiceUnavailable)
		}

		return
	}

	if !wait {
		restAPI.JSONResponse(w, "job accepted", jobID, http.StatusAccepted)
	}
}

// noopResponseWriter is used when we run HandleEvent asynchronously.
// It prevents writes to the original HTTP connection after we've already responded.
type noopResponseWriter struct{}

func (noopResponseWriter) Header() http.Header       { return http.Header{} }
func (noopResponseWriter) Write([]byte) (int, error) { return 0, nil }
func (noopResponseWriter) WriteHeader(_ int)         {}
