package docker

import (
	"strings"

	"github.com/kimdre/doco-cd/internal/docker/swarm"
)

// docoCDLabelNamesMetadata contains the metadata labels used by DocoCD.
type docoCDLabelNamesMetadata struct {
	Manager string // Name of the deployment manager (e.g., DocoCD)
	Version string // Doco-CD version used at the time of deployment
}

// DocoCDLabelNamesDeployment contains the labels used by DocoCD to identify deployed containers.
type docoCdLabelNamesDeployment struct {
	Name                 string // Name of the deployment
	Timestamp            string // Timestamp of deployment in RFC3339 format
	ComposeHash          string // SHA256 hash of the generated compose project contents
	WorkingDir           string // Working Directory where the deployment gets executed
	ConfigTarget         string // Deployment config target suffix (e.g., "nas" for .doco-cd.nas.yml)
	TargetRef            string // Target reference (branch/tag) of the deployment
	Trigger              string // Poll or SHA of the commit that triggered the deployment
	CommitSHA            string // SHA of the commit that is currently deployed
	ConfigHash           string // SHA256 hash of the deploy-config used during deployment
	InlineFingerprint    string // Fingerprint of the inline deployment definition in the app config, only set for inline deployments
	AutoDiscovery        string // Whether the deployment was auto-discovered
	AutoDiscoveryConfig  string // JSON-serialized AutoDiscoveryConfig settings
	Autostart            string // Whether deployment should start the service automatically
	PreserveReplicas     string // Whether Swarm deployments keep the live replica count of a replicated service
	OneShot              string // Whether the service is expected to complete successfully and exit
	RecreateIgnore       string // Whether the deployment file changes should ignore recreate
	RecreateIgnoreSignal string // Signal service when deployment file changes and ignore recreate
	CertExpiry           string // RFC3339 timestamp of the earliest expiry among the deployment's cert-bearing external secrets
	CertRotatable        string // Whether all cert-bearing external secrets for this deployment can be auto-rotated (issued via a role, as opposed to read-only refs)
	CertState            string // JSON-serialized deployed pki-role cert refs and serials for revocation-aware rotation checks
	PinnedRevisions      string // Comma-separated source revisions whose artifacts are still mounted by a service because their content is unchanged
	LiveResources        string // Comma-separated repository paths a service mounts from its stack's live directory (see recreate.ignore)
	LifecycleHooks       string // Comma-separated Compose lifecycle hook phases that the service declares (pre_start, post_start, pre_stop)
	ContentDigest        string // SHA256 digest of the inline secret and config values (environment/content) that a service consumes
}

// docoCdLabelNamesSource contains the labels used by DocoCD to identify the deployment source.
type docoCdLabelNamesSource struct {
	Type             string // Source type (git or oci)
	Name             string // Repository or artifact name
	ConfigRevision   string // Immutable revision containing the deployment config
	ConfigWorkingDir string // Host path to the config source artifact
	// URL is the resolved URL used to fetch and name the on-disk source
	// directory containing the deploy config. It intentionally remains the
	// config-containing source when repository_url selects a different
	// deployment repository. It may differ from the webhook/poll payload's
	// browsable URL (used only transiently for commit-status posting during
	// the triggering run), e.g. when a Git host serves HTTP(S) and SSH on
	// different hosts/ports. Consumers that reconstruct the config source
	// path or verify its identity (scheduler, auto-discovery, migration)
	// must use this label.
	URL string
}

// docoCdLabelNames contains the labels used by DocoCD to identify deployed containers and their metadata.
type docoCdLabelNames struct {
	Metadata   docoCDLabelNamesMetadata   // Metadata about the deployment manager
	Deployment docoCdLabelNamesDeployment // Labels related to the deployment
	Source     docoCdLabelNamesSource     // Labels related to the deployment source
}

// DocoCDLabels contains the label key names used by DocoCD to identify deployed containers and their metadata.
var DocoCDLabels = docoCdLabelNames{
	Metadata: docoCDLabelNamesMetadata{
		Manager: "cd.doco.metadata.manager",
		Version: "cd.doco.metadata.version",
	},
	Deployment: docoCdLabelNamesDeployment{
		Name:                 "cd.doco.deployment.name",
		Timestamp:            "cd.doco.deployment.timestamp",
		ComposeHash:          "cd.doco.deployment.compose.sha",
		WorkingDir:           "cd.doco.deployment.working_dir",
		ConfigTarget:         "cd.doco.deployment.config.target",
		TargetRef:            "cd.doco.deployment.target.ref",
		CommitSHA:            "cd.doco.deployment.target.sha",
		Trigger:              "cd.doco.deployment.trigger",
		ConfigHash:           "cd.doco.deployment.config.sha",
		InlineFingerprint:    "cd.doco.deployment.config.inline.sha",
		AutoDiscovery:        "cd.doco.deployment.auto_discovery",
		AutoDiscoveryConfig:  "cd.doco.deployment.auto_discovery.config",
		Autostart:            "cd.doco.deployment.autostart",
		PreserveReplicas:     swarm.PreserveReplicasLabel,
		OneShot:              "cd.doco.deployment.one_shot",
		RecreateIgnore:       "cd.doco.deployment.recreate.ignore",
		RecreateIgnoreSignal: "cd.doco.deployment.recreate.ignore.signal",
		CertExpiry:           "cd.doco.deployment.cert.expiry",
		CertRotatable:        "cd.doco.deployment.cert.rotatable",
		CertState:            "cd.doco.deployment.cert.state",
		PinnedRevisions:      "cd.doco.deployment.pinned_revisions",
		LiveResources:        "cd.doco.deployment.live_resources",
		LifecycleHooks:       "cd.doco.deployment.lifecycle_hooks",
		ContentDigest:        "cd.doco.deployment.content.sha",
	},
	Source: docoCdLabelNamesSource{
		Type:             "cd.doco.source",
		Name:             "cd.doco.source.name",
		URL:              "cd.doco.source.url",
		ConfigRevision:   "cd.doco.source.config.revision",
		ConfigWorkingDir: "cd.doco.source.config.working_dir",
	},
}

// jobLabelPrefix is the common prefix of all labels that configure scheduled jobs.
const jobLabelPrefix = "cd.doco.job."

var docoCDJobLabelNames = struct {
	JobEnabled             string // Enable scheduling for a service/container
	JobInstance            string // Scheduler instance assigned to this job
	JobSchedule            string // Schedule of the job in 5-field cron format or @every duration
	JobWaitRunning         string // Override if deployment waits for this running job based on wait_running_jobs
	JobSkipRunning         string // Skip a schedule trigger when a previous run is still in progress
	JobExecutionMode       string // Defines if a run restarts/reruns the job or starts an ephemeral one-off execution
	JobEphemeral           string // Marks a runtime-created scheduler one-off target that should be ignored as drift
	JobSourceServiceID     string // Identifies the source service of a runtime-created Swarm one-off target
	JobRunID               string // Identifies one recoverable scheduled one-off execution
	JobScheduledAt         string // Original scheduled timestamp for a one-off execution
	JobStartedAt           string // Original start timestamp for a one-off execution
	JobNotifyOn            string // Controls notification behavior: none, success, failure, all
	JobSwarmReplicas       string // Number of replicas for one-off replicated-job runs in swarm mode
	JobRestartReplicas     string // Intended replica count for swarm restart-mode jobs deployed at 0 replicas
	JobLastRun             string // Timestamp of the last run in RFC3339 format
	JobNextRun             string // Timestamp of the next scheduled run in RFC3339 format
	JobStopServices        string // Comma-separated list of services to stop before the job runs and restart after
	JobStopServicesTimeout string // Explicit timeout in seconds used when stopping stop_services targets
	JobTimeout             string // Maximum runtime of one scheduled run as a Go duration
}{
	JobEnabled:             "cd.doco.job.enabled",
	JobInstance:            "cd.doco.job.instance",
	JobSchedule:            "cd.doco.job.schedule",
	JobWaitRunning:         "cd.doco.job.wait_running_jobs",
	JobSkipRunning:         "cd.doco.job.skip_running",
	JobExecutionMode:       "cd.doco.job.execution_mode",
	JobEphemeral:           "cd.doco.job.ephemeral",
	JobSourceServiceID:     "cd.doco.job.source_service_id",
	JobRunID:               "cd.doco.job.run_id",
	JobScheduledAt:         "cd.doco.job.scheduled_at",
	JobStartedAt:           "cd.doco.job.started_at",
	JobNotifyOn:            "cd.doco.job.notify_on",
	JobSwarmReplicas:       "cd.doco.job.swarm.replicas",
	JobRestartReplicas:     "cd.doco.job.swarm.restart_replicas",
	JobLastRun:             "cd.doco.job.last_run",
	JobNextRun:             "cd.doco.job.next_run",
	JobStopServices:        "cd.doco.job.stop_services",
	JobStopServicesTimeout: "cd.doco.job.stop_services.timeout",
	JobTimeout:             "cd.doco.job.timeout",
}

// DocoCDJobLabels exposes the scheduler/job labels for consumers outside this package.
var DocoCDJobLabels = docoCDJobLabelNames

// ExtractOciArtifactTag extracts the tag from OCI artifact references (e.g., "main" from "ghcr.io/kimdre/doco-cd_tests:main").
// For Git references (e.g., "refs/heads/main", "feat/app/this", "v1.0.0-rc.1", "my/app"), it returns them as-is.
// For OCI artifact references with explicit tags, it returns the tag portion after the colon.
// For OCI artifact references with digests, it extracts the digest hash.
// If the reference has no tag or digest, it returns the original reference as-is (treated as Git reference).
func ExtractOciArtifactTag(reference string) string {
	reference = strings.TrimSpace(reference)
	if reference == "" {
		return ""
	}

	// If it starts with "refs/" it's a git reference, keep it as-is
	if strings.HasPrefix(reference, "refs/") {
		return reference
	}

	// Look for @ (digest) or : (tag) separators
	atIdx := strings.LastIndex(reference, "@")
	colonIdx := strings.LastIndex(reference, ":")
	lastSlash := strings.LastIndex(reference, "/")

	// Only extract if there's an explicit tag (":") or digest ("@")
	// Otherwise treat as a git reference and keep as-is
	// (e.g., "my/app" could be Docker Hub without tag OR a git branch - keep as-is)

	// Check for tag case: registry/repo:tag (has ":" somewhere)
	if colonIdx >= 0 && colonIdx > lastSlash {
		// Tag is after the last "/" - this is an OCI artifact tag
		return reference[colonIdx+1:]
	}

	// Check for digest case: registry/repo@sha256:hash (has "@" somewhere)
	if atIdx >= 0 {
		// Extract digest portion (after @)
		digestPart := reference[atIdx+1:]
		// Digest format is algorithm:hash, we want just the hash
		if _, after, ok := strings.Cut(digestPart, ":"); ok {
			return after
		}

		return digestPart
	}

	// No explicit tag or digest - treat as git reference and keep as-is
	// This includes: "main", "v1.0.0-rc.1", "feat/app", "feat/app/this", "my/app", etc.
	return reference
}

// SourceTypeLabelValue resolves a stable label value ("git" or "oci") from a primary source,
// with a fallback (e.g. deploy config source) when the primary is empty or unknown.
func SourceTypeLabelValue(primary, fallback string) string {
	normalize := func(v string) string {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "oci":
			return "oci"
		case "git":
			return "git"
		default:
			return ""
		}
	}

	if p := normalize(primary); p != "" {
		return p
	}

	if f := normalize(fallback); f != "" {
		return f
	}

	return "git"
}

// ParsePinnedRevisions returns the revisions listed in a pinned revisions label value
// (see DocoCDLabels.Deployment.PinnedRevisions), ignoring empty entries.
func ParsePinnedRevisions(value string) []string {
	var revisions []string

	for revision := range strings.SplitSeq(value, ",") {
		if revision = strings.TrimSpace(revision); revision != "" {
			revisions = append(revisions, revision)
		}
	}

	return revisions
}

// FormatPinnedRevisions returns the pinned revisions label value for revisions.
func FormatPinnedRevisions(revisions []string) string {
	return strings.Join(revisions, ",")
}
