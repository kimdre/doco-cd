package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/config/poll"

	"github.com/kimdre/doco-cd/internal/git"
	"github.com/kimdre/doco-cd/internal/git/ssh"
	"github.com/kimdre/doco-cd/internal/graceful"

	"github.com/kimdre/doco-cd/internal/reconciliation"
	"github.com/kimdre/doco-cd/internal/source"

	"github.com/kimdre/doco-cd/cmd/doco-cd/healthcheck"
	"github.com/kimdre/doco-cd/internal/api"
	"github.com/kimdre/doco-cd/internal/certrotation"
	"github.com/kimdre/doco-cd/internal/controlplane"
	"github.com/kimdre/doco-cd/internal/gc"
	"github.com/kimdre/doco-cd/internal/scheduler"
	"github.com/kimdre/doco-cd/internal/secretprovider"
	"github.com/kimdre/doco-cd/internal/secretprovider/openbao"
	sourcecache "github.com/kimdre/doco-cd/internal/source/cache"
	"github.com/kimdre/doco-cd/internal/source/store"
	"github.com/kimdre/doco-cd/internal/syncwindow"

	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/docker/registryauth"
	"github.com/kimdre/doco-cd/internal/filesystem"
	"github.com/kimdre/doco-cd/internal/logger"
	"github.com/kimdre/doco-cd/internal/mcp"
	"github.com/kimdre/doco-cd/internal/migration"
	"github.com/kimdre/doco-cd/internal/notification"
	"github.com/kimdre/doco-cd/internal/profiling"
	"github.com/kimdre/doco-cd/internal/prometheus"
	"github.com/kimdre/doco-cd/internal/selfupdate"
)

// GetProxyUrlRedacted hides proxy passwords and standalone tokens in logs.
func GetProxyUrlRedacted(proxyURL string) string {
	u, err := url.Parse(proxyURL)
	if err != nil || (u.Host == "" && strings.Contains(proxyURL, "@")) {
		return "[invalid proxy URL]"
	}

	// Redacted keeps the username, which can be a token without a password.
	if password, _ := u.User.Password(); password == "" {
		u.User = nil
	}

	return u.Redacted()
}

// CreateMountpointSymlink creates the Symlink for the data mount point to reflect the data volume path in the container.
// Required so that the docker cli client is able to read/parse certain files (like .env files) in docker.LoadCompose.
func CreateMountpointSymlink(m container.MountPoint) error {
	// if source ends with `/` path.Dir will like remove `/`,
	// like `/data/dococd/` -> /data/dococd which is not what we want.
	source := filepath.Clean(m.Source)
	destination := filepath.Clean(m.Destination)

	if source == destination {
		return nil
	}

	symlinkParentDir := filepath.Dir(source)

	err := os.MkdirAll(symlinkParentDir, filesystem.PermDir)
	if err != nil {
		return fmt.Errorf("failed to create parent directory %s: %w", symlinkParentDir, err)
	}

	err = os.Symlink(destination, source)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			// If the symlink already exists, we can ignore the error
			err = nil
		}

		return err
	}

	return nil
}

func resolveDataMountPoint(
	dataHostPath string,
	dataMountPath string,
	detectMountPoint func() (container.MountPoint, error),
) (container.MountPoint, error) {
	if dataHostPath != "" {
		return container.MountPoint{
			Type:        "bind",
			Source:      dataHostPath,
			Destination: dataMountPath,
			Mode:        "rw",
			RW:          true,
		}, nil
	}

	return detectMountPoint()
}

func detectDataMountPoint(
	dataMountPath string,
	getContainerID func() (string, error),
	getMountPoint func(string, string) (container.MountPoint, error),
) (container.MountPoint, error) {
	appContainerID, err := getContainerID()
	if err != nil {
		return container.MountPoint{}, fmt.Errorf("failed to retrieve doco-cd container id: %w", err)
	}

	mountPoint, err := getMountPoint(appContainerID, dataMountPath)
	if err != nil {
		return container.MountPoint{}, fmt.Errorf("failed to retrieve %s mount point for container %s: %w", dataMountPath, appContainerID, err)
	}

	return mountPoint, nil
}

func configureGitAuth(log *slog.Logger, c *app.Config) {
	c.ConfigureGitAuth()

	if credential := c.GlobalGitHTTPCredentialName(); c.GitAuthAllowAnyHost && credential != "" {
		log.Warn("GIT_AUTH_ALLOW_ANY_HOST is enabled: the global Git credential is sent to every HTTP(S) host "+
			"without a GIT_AUTH_DOMAINS match, including hosts from webhooks, API calls, and repository content. "+
			"Set GIT_AUTH_DOMAINS instead to limit the hosts",
			slog.String("credential", credential))
	}
}

func main() {
	// Deprecated: use the standalone /healthcheck binary instead. Keep this
	// compatibility path for existing healthcheck configurations.
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		slog.Warn("'/doco-cd healthcheck' is deprecated; use '/healthcheck' instead")

		if err := healthcheck.Run(context.Background(), os.LookupEnv); err != nil {
			os.Exit(1)
		}

		return
	}

	// split to app to make defer work when os.Exit().
	if err := run(); err != nil {
		slog.Error("application stopped with error", logger.ErrAttr(err))
		os.Exit(1)
	}

	slog.Info("application stopped normally")
}

// run is the main entry point for the application.
// It initializes the application, sets up necessary resources, and starts the server.
func run() error {
	applySelf := len(os.Args) > 1 && os.Args[1] == "apply-self"

	var pollSignalCh <-chan os.Signal

	if !applySelf {
		// Subscribe before loading configuration. Without a subscription, SIGHUP can stop the process.
		signals, stop := notifyPollSignals()
		defer stop()

		pollSignalCh = signals
	}

	ctx, rootCancel := context.WithCancel(context.Background())

	defer rootCancel()

	// Set the default log level to debug
	log := logger.New(slog.LevelDebug)

	// Get the application configuration
	c, err := app.GetConfig()
	if err != nil {
		log.Critical("failed to get application configuration", logger.ErrAttr(err))
		return err
	}

	notifier, err := notification.New(notification.Config{
		APIURL:                string(c.AppriseApiURL),
		NotifyURLs:            c.AppriseNotifyUrls,
		NotifyLevel:           c.AppriseNotifyLevel,
		BodyTemplate:          c.AppriseNotifyBodyTemplate,
		TitleTemplate:         c.AppriseNotifyTitleTemplate,
		FailureRepeatInterval: c.AppriseNotifyRepeatInterval,
	})
	if err != nil {
		log.Critical("failed to configure notifications", logger.ErrAttr(err))

		return fmt.Errorf("failed to configure notifications: %w", err)
	}

	configureGitAuth(log.Logger, c)
	git.SetSyncConfig(c.GitRetryAttempts, c.GitRetryDelay, c.GitSyncTimeout)

	if err = ssh.ConfigureKnownHostsFile(c.SSHKnownHostsFile); err != nil {
		return fmt.Errorf("failed to configure SSH known_hosts: %w", err)
	}

	// Parse the log level from the app configuration
	logLevel, err := logger.ParseLevel(c.LogLevel)
	if err != nil {
		logLevel = slog.LevelInfo
	}

	// Set the actual log level
	log = logger.New(logLevel)

	if applySelf {
		return runApplySelf(ctx, log, c, os.Args[2:])
	}

	log.Info("starting application", slog.String("version", app.Version), slog.String("log_level", c.LogLevel))

	prometheus.AppInfo.WithLabelValues(app.Version, c.LogLevel, time.Now().Format(time.RFC3339)).Set(1)

	// Log if proxy is used
	if c.HttpProxy != (transport.ProxyOptions{}) {
		log.Info("using HTTP proxy", slog.String("url", GetProxyUrlRedacted(c.HttpProxy.URL)))
	} else {
		log.Debug("no HTTP proxy configured")
	}

	// Test/verify the connection to the docker socket
	err, errType := docker.VerifyDockerAPIAccess()
	if err != nil {
		log.Critical(errType.Error(), logger.ErrAttr(err))
		return err
	}

	log.Debug("connection to docker socket was successful")

	dockerCli, err := docker.CreateDockerCli(c.DockerQuietDeploy)
	if err != nil {
		log.Critical("failed to create docker client", logger.ErrAttr(err))

		return err
	}

	dockerClient := dockerCli.Client()

	defer func(client client.APIClient) {
		log.Debug("closing docker client")

		err = client.Close()
		if err != nil {
			log.Error("failed to close docker client", logger.ErrAttr(err))
		}
	}(dockerClient)

	if err = registryauth.ValidateDockerConfig(dockerCli.ConfigFile()); err != nil {
		log.Critical("docker config validation failed", logger.ErrAttr(err), slog.String("config_file", dockerCli.ConfigFile().Filename))
		return err
	}

	if missing := registryauth.MissingConfiguredCredentialHelpers(dockerCli.ConfigFile()); len(missing) > 0 {
		for _, m := range missing {
			log.Warn("missing credential helper binary in container; image pulls from affected registries will fail",
				slog.String("helper", m.Helper),
				slog.String("binary", m.Binary),
				slog.Any("affected_registries", m.Registries),
				slog.String("config_file", dockerCli.ConfigFile().Filename),
			)
		}
	}

	if !c.DockerSwarmFeatures {
		log.Debug("swarm features disabled by configuration")
	} else if c.DockerSwarmHelperImageWithoutDigest() {
		log.Warn("DOCKER_SWARM_HELPER_IMAGE has no digest; Swarm nodes can run different image versions over time. Pin it with @sha256:<digest>",
			slog.String("image", c.DockerSwarmHelperImage),
		)
	}

	contexts := docker.NewContextRegistry(dockerCli, docker.ContextRegistryOptions{
		Quiet:         c.DockerQuietDeploy,
		SwarmFeatures: c.DockerSwarmFeatures,
	})
	defer func() {
		if closeErr := contexts.Close(); closeErr != nil {
			log.Error("failed to close docker context clients", logger.ErrAttr(closeErr))
		}
	}()

	defaultContext, err := contexts.Get(ctx, docker.DefaultContextName)
	if err != nil {
		log.Critical("failed to check default Docker context capabilities", logger.ErrAttr(err))
		return err
	}

	log.Debug("negotiated docker versions to use",
		slog.Group("versions",
			slog.String("docker_client", dockerClient.ClientVersion()),
			slog.String("docker_api", dockerCli.CurrentVersion()),
			slog.Bool("swarm_mode", defaultContext.SwarmMode),
		))

	dataMountPoint, err := resolveDataMountPoint(
		c.DataHostPath,
		c.DataMountPath,
		func() (container.MountPoint, error) {
			return detectDataMountPoint(
				c.DataMountPath,
				func() (string, error) {
					appContainerID, err := getAppContainerID()
					if err == nil {
						log.Debug("retrieved doco-cd container id", slog.String("container_id", appContainerID))
					}

					return appContainerID, err
				},
				func(containerID, destination string) (container.MountPoint, error) {
					return docker.GetMountPointByDestination(ctx, dockerClient, containerID, destination)
				},
			)
		},
	)
	if err != nil {
		log.Critical("failed to resolve doco-cd data mount point", logger.ErrAttr(err))
		return err
	}

	log.Debug("retrieved doco-cd data mount point",
		slog.Group("mount_point",
			slog.String("source", dataMountPoint.Source),
			slog.String("destination", dataMountPoint.Destination),
		),
	)

	// Check if data mount point is writable
	if err := docker.CheckMountPointWriteable(dataMountPoint); err != nil {
		log.Critical(fmt.Sprintf("failed to check if %s mount point is writable", c.DataMountPath), logger.ErrAttr(err))
		return err
	}

	if err := CreateMountpointSymlink(dataMountPoint); err != nil {
		log.Critical(fmt.Sprintf("failed to create symlink for %s mount point", dataMountPoint.Destination), logger.ErrAttr(err))

		return err
	}

	// Register the data directory before any source store is used, so the GC gates of the stores also record and
	// protect the stores nested in each other, which the source garbage collector relies on. They do so even while
	// it is disabled, so it knows about every nested store once it is enabled.
	sourcecache.SetSourceRoot(dataMountPoint.Destination)

	// Convert repositories using an old on-disk layout to the current store layout
	// before anything starts reading from or writing to the data mount point.
	// Must run here, synchronously, ahead of webhook/poll/scheduler startup.
	if err = migration.RunWithContexts(ctx, log.Logger, contexts, dataMountPoint.Source, dataMountPoint.Destination); err != nil {
		log.Error("failed to migrate legacy on-disk repository layouts; continuing startup", logger.ErrAttr(err))
	}

	selfUpdateStore := selfupdate.NewStore(c.DataMountPath)
	selfIdentity := resolveSelfIdentity(ctx, log, dockerClient)

	docker.ConfigureSelfUpdate(docker.SelfUpdateOptions{
		Enabled:       c.SelfUpdateEnabled,
		Identity:      selfIdentity,
		Strategy:      selfupdate.Strategy(c.SelfUpdateStrategy),
		Store:         selfUpdateStore,
		DataMountPath: c.DataMountPath,
		AppVersion:    app.Version,
	})

	if c.SelfUpdateEnabled && !selfIdentity.OK {
		log.Warn("self-update is enabled but this process runs neither in a compose-managed container nor in a swarm stack task, disabling it")
	}

	var wg sync.WaitGroup

	graceful.SafeGo(&wg, log.Logger,
		func() {
			notificationForNewAppVersion(log.Logger, notifier, c.VersionCheckEnabled)
		},
	)

	// Initialize SSH agent with the global and domain scoped SSH keys, if any are configured
	sshKeys := []ssh.KeyRecord{{PrivateKey: c.SSHPrivateKey, Passphrase: c.SSHPrivateKeyPassphrase}}
	for _, scoped := range c.GitAuthDomains {
		sshKeys = append(sshKeys, ssh.KeyRecord{PrivateKey: scoped.SSHPrivateKey, Passphrase: scoped.SSHPrivateKeyPassphrase})
	}

	ssh.RegisterSSHAgent(ctx, log.Logger, sshKeys)

	// Initialize the secret provider
	secretProvider, err := secretprovider.Initialize(ctx, c.SecretProvider, app.Version)
	if err != nil {
		log.Critical("failed to initialize secret provider", logger.ErrAttr(err))

		return err
	}

	if secretProvider != nil {
		defer secretProvider.Close()

		log.Info("secret provider initialized", slog.String("provider", secretProvider.Name()))
	}

	reconciliationManager, err := reconciliation.NewManager(reconciliation.Dependencies{
		AppConfig:                   c,
		DataMountPoint:              dataMountPoint,
		DockerCLI:                   dockerCli,
		Contexts:                    contexts,
		SecretProvider:              secretProvider,
		Notifier:                    notifier,
		MaxConcurrentDeployments:    c.MaxConcurrentDeployments,
		MaxConcurrentPreDeployments: c.MaxConcurrentPreDeployments,
	})
	if err != nil {
		log.Critical("failed to create reconciliation manager", logger.ErrAttr(err))

		return err
	}

	sourcePreparer, err := source.NewPreparer(source.Dependencies{
		AppConfig: c,
		Contexts:  contexts,
	})
	if err != nil {
		log.Critical("failed to create source preparer", logger.ErrAttr(err))

		return err
	}

	schedulerManager := scheduler.NewManager(contexts, log.Logger, &wg, secretProvider, notifier, reconciliationManager, docker.NewScheduledComposeOptions(c))

	var holdsRecovered <-chan struct{}
	if c.SchedulerEnabled {
		holdsRecovered = schedulerManager.HoldsRecovered()
	}

	deployment, err := controlplane.NewDeployment(controlplane.DeploymentDependencies{
		SourcePreparer: sourcePreparer,
		Reconciler:     reconciliationManager,
		Contexts:       contexts,
		DataMountPoint: dataMountPoint,
		HoldsRecovered: holdsRecovered,
	})
	if err != nil {
		log.Critical("failed to create deployment operation", logger.ErrAttr(err))

		return err
	}

	controlPlaneRuns := controlplane.NewRuns(
		ctx,
		log.Logger,
		controlplane.Dependencies{
			MaxRunsPerTrigger: map[controlplane.RunTrigger]int{
				controlplane.RunTriggerPoll:             50,
				controlplane.RunTriggerWebhook:          50,
				controlplane.RunTriggerScheduledJob:     50,
				controlplane.RunTriggerMirrorCompaction: 50,
			},
			ScheduledJobs:  schedulerManager,
			SecretProvider: secretProvider,
			StorageDir:     dataMountPoint.Destination,
			Poll: controlplane.PollDependencies{
				AppConfig:      c,
				DataMountPoint: dataMountPoint,
				DockerCLI:      dockerCli,
				Contexts:       contexts,
				Runner: func(ctx context.Context, pollConfig poll.Config, appConfig *app.Config, _ container.MountPoint,
					_ command.Cli, _ *docker.ContextRegistry, logger *slog.Logger, metadata notification.Metadata,
					_ secretprovider.SecretProvider, triggerReason string,
				) error {
					return selfupdate.WithPollLock(ctx, c.DataMountPath, func() error {
						return RunPoll(ctx, pollConfig, appConfig, logger, metadata, triggerReason, deployment, notifier)
					})
				},
			},
		},
	)
	schedulerManager.SetRunReporter(controlPlaneRuns)

	defer reconciliationManager.Close()
	defer wg.Wait()
	defer controlPlaneRuns.CloseAndWait()
	// Cancel lifecycle work before waiting, then close shared resources after all jobs stop.
	defer rootCancel()

	h := orchestrationHandler{
		appConfig:        c,
		controlPlaneRuns: controlPlaneRuns,
		contexts:         contexts,
		log:              log,
		secretProvider:   secretProvider,
		deployment:       deployment,
		notifier:         notifier,
	}

	apiHandler, err := api.NewHandler(api.Dependencies{
		AppConfig:      c,
		Logger:         log,
		DockerCLI:      dockerCli,
		Contexts:       contexts,
		Runs:           controlPlaneRuns,
		SecretProvider: secretProvider,
		HealthFailureReporter: func(w http.ResponseWriter, log *slog.Logger, jobID string, failureType, cause error) {
			reportHealthFailure(w, log, jobID, failureType, cause, notifier)
		},
	})
	if err != nil {
		log.Critical("failed to create API handler", logger.ErrAttr(err))

		return err
	}

	// Lifecycle work is cancelled on its own before the process hands over, so a
	// successor never competes with a scheduler that is still running here.
	workCtx, stopLifecycleWork := context.WithCancel(ctx)
	defer stopLifecycleWork()

	if selfIdentity.OK && selfIdentity.Swarm {
		graceful.SafeGo(&wg, log.Logger, func() {
			runSwarmSelfUpdateFinalizer(ctx, log, dockerCli, newSelfUpdateReporter(c, notifier), selfIdentity)
		})
	}

	// Compose uses its own journal and coordinator for container replacement.
	if selfIdentity.OK && !selfIdentity.Swarm {
		finalizeHandover, err := finalizeSelfUpdate(ctx, log, dockerClient, newSelfUpdateReporter(c, notifier), selfUpdateStore, selfIdentity, controlPlaneRuns)
		if err != nil {
			log.Critical("failed to finalize a pending self-update", logger.ErrAttr(err))

			return err
		}

		if finalizeHandover != nil {
			graceful.SafeGo(&wg, log.Logger, finalizeHandover)
		}

		graceful.SafeGo(&wg, log.Logger, func() {
			runSelfUpdateCoordinator(ctx, log, selfUpdateCoordinatorDeps{
				appConfig: c,
				client:    dockerClient,
				store:     selfUpdateStore,
				identity:  selfIdentity,
				runs:      controlPlaneRuns,
				notifier:  notifier,
				stopWork:  stopLifecycleWork,
			})
		})
	}

	logSyncWindows(log.Logger, c.SyncWindows, time.Now())

	recovery, err := controlplane.NewRecovery(controlplane.RecoveryDependencies{
		AppConfig:      c,
		Logger:         log.Logger,
		Contexts:       contexts,
		Jobs:           reconciliationManager,
		DataMountPoint: dataMountPoint,
		PollSourceRef: func(pollConfig poll.Config) string {
			sourceRef, _ := pollSourceRef(pollConfig, c)

			return sourceRef
		},
	})
	if err != nil {
		log.Critical("failed to create reconciliation recovery", logger.ErrAttr(err))

		return err
	}

	recovered := recovery.Register(workCtx)

	if len(c.PollConfig) > 0 {
		log.Info(
			"poll configuration found, scheduling polling jobs",
			slog.Any("poll_config", logger.BuildSliceLogValue(c.PollConfig, "Deployments.Internal")),
		)

		for _, pollConfig := range c.PollConfig {
			err = StartPoll(ctx, &h, pollConfig, &wg)
			if err != nil {
				log.Critical("failed to scheduling polling jobs", logger.ErrAttr(err))

				return err
			}
		}
	}

	if c.SchedulerEnabled {
		graceful.SafeGo(&wg, log.Logger, func() {
			schedulerManager.Start(workCtx)
		})
	} else {
		log.Info("scheduler disabled by configuration")
	}

	graceful.SafeGo(&wg, log.Logger, func() {
		startupPollsDone := make(chan struct{})

		go func() {
			h.startupPolls.Wait()
			close(startupPollsDone)
		}()

		recovery.Activate(workCtx, recovered, holdsRecovered, startupPollsDone)
	})

	if c.CertRotationEnabled {
		if c.SecretProvider != openbao.Name {
			log.Warn(
				"certificate rotation is enabled but the configured secret provider does not support it, disabling",
				slog.String("secret_provider", c.SecretProvider),
			)
		} else {
			rotationOptions := docker.NewCertificateRotationOptions(c)
			rotationOptions.Admission = reconciliationManager.AdmitCertificateRotation
			watcher := certrotation.New(contexts, log.Logger, h.secretProvider, c.CertRotationThreshold, c.CertRotationCheckInterval, rotationOptions)

			graceful.SafeGo(&wg, log.Logger, func() {
				watcher.Start(workCtx)
			})
		}
	} else if c.SecretProvider == openbao.Name {
		log.Info("certificate rotation watcher disabled by configuration")
	}

	if c.ArtifactGCEnabled {
		sweeper := gc.New(
			contexts,
			log.Logger,
			dataMountPoint.Source,
			dataMountPoint.Destination,
			store.GCOptions{
				RetentionRecords: c.ArtifactGCRetentionRecords,
				RetentionTTL:     c.ArtifactGCRetentionTTL,
			},
			c.ArtifactGCInterval,
		)

		graceful.SafeGo(&wg, log.Logger, func() {
			sweeper.Start(ctx)
		})
	} else {
		log.Info("artifact garbage collector disabled by configuration")
	}

	if c.SourceGCEnabled {
		sourceSweeper := gc.NewSourceSweeper(
			contexts,
			log.Logger,
			dataMountPoint.Source,
			dataMountPoint.Destination,
			c.SourceGCRetentionTTL,
			c.SourceGCInterval,
		)

		graceful.SafeGo(&wg, log.Logger, func() {
			sourceSweeper.Start(ctx)
		})
	} else {
		// Evicted source data whose removal was interrupted is removed even after eviction was disabled.
		gc.PurgeSourceTombstones(log.Logger, dataMountPoint.Destination)
		log.Debug("source garbage collector disabled by configuration")
	}

	apiMounts := api.Mounts{
		Webhook: http.HandlerFunc(h.WebhookHandler),
	}

	if c.McpEnabled && len(c.APIKeys) > 0 {
		mcpHandler, err := mcp.NewHandler(mcp.Dependencies{
			Version:              app.Version,
			APIKeys:              c.APIKeys,
			MaxPayloadSize:       c.MaxPayloadSize,
			TrustedProxyHeader:   c.TrustedProxyHeader,
			TrustedProxyNetworks: c.TrustedProxyNetworks,
			Logger:               log,
			DockerCLI:            dockerCli,
			Contexts:             contexts,
			Runs:                 controlPlaneRuns,
			SyncWindows:          c.SyncWindows,
		})
		if err != nil {
			log.Critical("failed to create MCP handler", logger.ErrAttr(err))

			return err
		}

		apiMounts.MCP = mcpHandler
	}

	if err := registryApiServer(c, apiHandler, apiMounts, log); err != nil {
		log.Critical("failed to register API server", logger.ErrAttr(err))

		return err
	}

	if c.DockerSwarmFeatures {
		prometheus.SetServiceStateSource(docker.NewServiceStateSource(contexts, log.Logger))
	}

	prometheus.RegisterServer(c.MetricsBindAddress, c.MetricsPort, c.HttpTLSCertFile, c.HttpTLSKeyFile, log)

	if c.PprofEnabled {
		profiling.RegisterServer(c.PprofPort, log)
	}

	drainPollSignal(pollSignalCh, log.Logger)

	// The handover stops new signal polls and waits for active runs to finish.
	graceful.SafeGo(&wg, log.Logger, func() {
		runPollSignalLoop(workCtx, pollSignalCh, c.PollConfig, controlPlaneRuns.TriggerConfiguredPolls, log.Logger)
	})

	if err := graceful.Serve(log.Logger); err != nil {
		log.Critical("failed to serve", logger.ErrAttr(err))
		return err
	}

	return nil
}

// logSyncWindows logs every configured sync window and whether it is active at now.
func logSyncWindows(log *slog.Logger, policy *syncwindow.Policy, now time.Time) {
	for _, status := range policy.Statuses(now) {
		attrs := []any{
			slog.String("name", status.Name),
			slog.String("kind", string(status.Kind)),
			slog.String("schedule", status.Schedule),
			slog.String("duration", status.Duration),
			slog.String("timezone", status.Timezone),
			slog.Any("repositories", status.Repositories),
			slog.Any("deployments", status.Deployments),
			slog.Any("contexts", status.Contexts),
			slog.Bool("manual_sync", status.ManualSync),
			slog.Bool("active", status.Active),
		}

		if status.ActiveUntil != nil {
			attrs = append(attrs, slog.Time("active_until", *status.ActiveUntil))
		}

		if status.NextStart != nil {
			attrs = append(attrs, slog.Time("next_start", *status.NextStart))
		}

		log.Info("sync window configured", attrs...)
	}
}
