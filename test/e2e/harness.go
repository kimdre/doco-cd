//go:build e2e

// Package e2e runs black-box tests against a real doco-cd instance built
// from the working tree next to a tiny anonymous git server.
// Scenarios drive it the way a user would: commit changes, wait, assert
// on containers and daemon state with the docker client.
package e2e

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.yaml.in/yaml/v4"

	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/docker/jsonstream"
	"github.com/kimdre/doco-cd/internal/restapi"
)

// repoDir is the doco-cd repo root, relative to this package (test/e2e).
const repoDir = "../.."

const (
	e2eStopTimeout = time.Second
	daemonHTTPPort = "80/tcp"
)

// Harness owns one gitserver + one doco-cd container built from the working
// tree, plus the host-side git repo the daemon polls. Every scenario gets
// its own instance (own network, own containers, own workdir), so scenarios
// can run in parallel and don't share daemon state.
type Harness struct {
	t        *testing.T
	ctx      context.Context
	scenario string

	workDir      string // host tmp dir: repos/<scenario>.git + src/<scenario>
	repoPath     string // bare repo dir the gitserver container mounts read-only
	worktree     string // host worktree dir used to build fixture/commits
	pollConfig   string
	pollDocument string // overrides the default single-git-entry poll config
	pollInterval time.Duration
	pollTarget   string
	dataVolume   string
	volumes      []string
	extraStacks  []string
	env          map[string]string

	// teardownHooks run after the scenario stacks are removed.
	teardownHooks []func()

	// preCommitHook runs after the fixture is copied into the worktree but
	// before the initial commit, for scenarios that need to inject a value
	// only known once the scenario network exists (e.g. PushOCIArtifact's
	// registry reference) into a fixture file before it's committed.
	preCommitHook func()
	ociRegistry   *ociTestRegistry // registry PushOCIArtifact attached to h.net, if any

	repo     *git.Repository
	wt       *git.Worktree
	gitlinks map[string]plumbing.Hash // submodule paths staged as gitlinks on the next RepoPush
	docker   *client.Client
	net      *testcontainers.DockerNetwork
	gitSrv   testcontainers.Container
	daemon   testcontainers.Container
	// daemonEndpoint caches the API base URL of the current daemon container.
	daemonEndpoint string

	selfUpdate           bool
	selfStack            string
	selfService          string
	selfImageRepo        string
	selfPredecessorImage string
	bootstrap            testcontainers.Container
	selfLogCache         map[string]string
	selfLogMarks         []map[string]int
	selfLogMu            sync.Mutex
	selfLogStop          chan struct{}
	selfLogDone          chan struct{}

	remoteContext    bool
	remoteSwarm      bool
	contextConfigDir string
	remoteDaemon     testcontainers.Container
	remoteDocker     *client.Client

	// apiKey enables the daemon REST API and publishes its HTTP port.
	apiKey string

	// lastCommitTime keeps commit times strictly increasing, git only stores seconds.
	lastCommitTime time.Time
	// notificationsSeen is the per-stack cursor of NextNotification.
	notificationsSeen map[string]int

	teardownOnce sync.Once
}

var (
	suiteHarnessesMu sync.Mutex
	suiteHarnesses   []*Harness

	buildGitServerImageOnce = sync.OnceValues(buildGitServerImage)
	buildDaemonImageOnce    = sync.OnceValues(buildDaemonImage)
	buildPreloadArchiveOnce = sync.OnceValues(buildPreloadArchive)

	// preloadArchivePath is the archive that buildPreloadArchive created.
	// TestMain removes it. It is empty when no scenario built the archive.
	preloadArchivePath atomic.Pointer[string]
)

// remotePreloadImages are the fixture images that scenarios deploy to the
// remote Docker daemon. Each remote daemon starts with an empty image store.
// The harness saves these images from the host daemon once and loads them into
// each remote daemon, so parallel scenarios do not pull them from Docker Hub
// and hit its rate limit.
var remotePreloadImages = []string{"alpine:3.22", "alpine:3.21"}

// NewHarness prepares a harness for the given scenario. Call Start to bring
// up the gitserver + doco-cd containers.
func NewHarness(t *testing.T, scenario string) *Harness {
	t.Helper()

	dockerCli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatalf("docker client: %v", err)
	}

	workDir, err := os.MkdirTemp("", "doco-cd-e2e-"+scenario+"-")
	if err != nil {
		t.Fatalf("create temp work dir: %v", err)
	}

	keepAlive := keepComponentsAcrossSuite()

	h := &Harness{
		t:          t,
		ctx:        context.Background(),
		scenario:   scenario,
		workDir:    workDir,
		dataVolume: "doco-cd-e2e-data-" + filepath.Base(workDir),
		docker:     dockerCli,
	}
	h.repoPath = filepath.Join(h.workDir, "repos", scenario+".git")
	h.worktree = filepath.Join(h.workDir, "src", scenario)

	if keepAlive {
		registerSuiteHarness(h)
	} else {
		t.Cleanup(h.teardown)
	}

	t.Cleanup(h.logFailure)

	return h
}

// EnableRemoteContext adds a second disposable Docker daemon exposed to doco-cd
// as the named context "remote". Call before Start.
func (h *Harness) EnableRemoteContext() {
	h.t.Helper()
	h.remoteContext = true
}

// EnableRemoteSwarmContext uses an isolated Swarm manager without changing the host daemon.
func (h *Harness) EnableRemoteSwarmContext() {
	h.t.Helper()
	h.remoteContext = true
	h.remoteSwarm = true
}

// EnableAPI enables the daemon REST API with apiKey and publishes the daemon
// HTTP port to the host for APIRequest. Call before Start.
func (h *Harness) EnableAPI(apiKey string) {
	h.t.Helper()

	h.EnableAPIKeys(apiKey, restapi.Keyring{{Key: apiKey, Role: restapi.RoleFull}})
}

// EnableAPIKeys enables the REST API with multiple keys and selects a default key.
func (h *Harness) EnableAPIKeys(apiKey string, keys restapi.Keyring) {
	h.t.Helper()

	if apiKey == "" {
		h.t.Fatal("REST API key must not be empty")
	}

	if err := keys.Validate(); err != nil {
		h.t.Fatalf("invalid REST API keys: %v", err)
	}

	found := false

	for _, key := range keys {
		if key.Key == apiKey {
			found = true
			break
		}
	}

	if !found {
		h.t.Fatal("default REST API key is not configured")
	}

	data, err := yaml.Marshal(keys)
	if err != nil {
		h.t.Fatalf("marshal REST API keys: %v", err)
	}

	h.apiKey = apiKey
	h.SetEnv("API_KEYS", string(data))
}

// TrackVolume registers a scenario-owned named volume for teardown.
func (h *Harness) TrackVolume(name string) {
	h.t.Helper()
	h.volumes = append(h.volumes, name)
}

// TrackStack registers a stack for teardown whose name cannot be discovered
// from the scenario's own .doco-cd.yml files - an OCI-sourced deployment, say,
// where the deploy config lives inside the artifact.
func (h *Harness) TrackStack(name string) {
	h.t.Helper()
	h.extraStacks = append(h.extraStacks, name)
}

// OnTeardown registers a function that runs at teardown after the scenario
// stacks are removed. Use it for resources that "docker stack rm" does not
// remove. The function can run after the test has ended, so it must not use
// the test log.
func (h *Harness) OnTeardown(hook func()) {
	h.t.Helper()
	h.teardownHooks = append(h.teardownHooks, hook)
}

// SetEnv adds an environment variable to the test daemon, overriding the
// harness default of the same name. Call before Start.
func (h *Harness) SetEnv(key, value string) {
	h.t.Helper()

	if h.env == nil {
		h.env = map[string]string{}
	}

	h.env[key] = value
}

// SetPollInterval sets the poll interval for the test daemon.
// Call before Start.
func (h *Harness) SetPollInterval(interval time.Duration) {
	h.t.Helper()
	h.pollInterval = interval
}

// SetPollDocument replaces the harness default poll configuration (a single
// git entry pointing at the scenario repo) with the given YAML document, for
// scenarios that poll something else - an OCI artifact, say. Call before Start.
func (h *Harness) SetPollDocument(doc string) {
	h.t.Helper()
	h.pollDocument = doc
}

// SetPreCommitHook registers fn to run after the fixture is copied into the
// worktree but before the initial commit. Use it when a fixture file needs a
// value that's only known once the scenario network exists, such as the
// registry reference PushOCIArtifact returns. Call before Start.
func (h *Harness) SetPreCommitHook(fn func()) {
	h.t.Helper()
	h.preCommitHook = fn
}

// ensureNetwork creates the scenario's Docker network on first use. Start
// calls it unconditionally, but helpers that need the network earlier (e.g.
// PushOCIArtifact, called before Start to compute a poll document) can call
// it directly without creating a second network.
func (h *Harness) ensureNetwork() *testcontainers.DockerNetwork {
	h.t.Helper()

	if h.net != nil {
		return h.net
	}

	net, err := tcnetwork.New(h.ctx)
	if err != nil {
		h.t.Fatalf("create network: %v", err)
	}

	h.net = net

	return h.net
}

// PushOCIArtifact builds files as a doco-cd v1 OCI artifact under tag and
// pushes it to the suite's shared test registry (started once and reused
// across every scenario) instead of relying on an externally published
// fixture image. It returns a reference reachable from containers on this
// harness's own network - see ociTestRegistry.pushArtifact for why that
// reference works without extra insecure-registry configuration.
//
// Call before Start when the reference has to go straight into a poll
// document, or from a function registered with SetPreCommitHook when it has
// to be substituted into a fixture file before the initial commit.
func (h *Harness) PushOCIArtifact(tag string, files map[string]string) string {
	h.t.Helper()

	return h.pushOCI(tag, func(ref name.Reference) error {
		_, err := pushOCIArtifact(ref, files)

		return err
	})
}

// PushComposeOCIArtifact builds files as a compose project OCI artifact (the
// shape docker/compose's own "include: oci://..." loader expects, not
// doco-cd's OCI source format) and pushes it under tag to the suite's shared
// test registry. See PushOCIArtifact for the shared setup and returned
// reference.
func (h *Harness) PushComposeOCIArtifact(tag string, files map[string]string) string {
	h.t.Helper()

	return h.pushOCI(tag, func(ref name.Reference) error {
		_, err := pushComposeOCIArtifact(ref, files)

		return err
	})
}

// pushOCI starts (or reuses) the suite's shared test registry, attaches it to
// this harness's network, and runs push against a reference resolved on that
// registry, returning the reference reachable from containers on h.net.
func (h *Harness) pushOCI(tag string, push func(ref name.Reference) error) string {
	h.t.Helper()

	reg, err := ensureOCIRegistry(h.ctx, h.docker)
	if err != nil {
		h.t.Fatalf("start OCI test registry: %v", err)
	}

	h.ensureNetwork()

	h.ociRegistry = reg

	repo := h.scenario + "-" + tag

	containerRef, err := reg.pushArtifact(h.ctx, h.net.Name, repo, tag, push)
	if err != nil {
		h.t.Fatalf("push OCI test artifact: %v", err)
	}

	return containerRef
}

// SetPollTarget makes the daemon read .doco-cd.<target>.yml instead of
// .doco-cd.yml, like a poll config entry with `target:`. Call before Start.
func (h *Harness) SetPollTarget(target string) {
	h.t.Helper()
	h.pollTarget = target
}

// Start creates the initial fixture commit, builds and starts the gitserver
// + doco-cd containers, and waits for the daemon to become healthy.
func (h *Harness) Start() {
	h.t.Helper()

	h.logf("preparing scenario %q", h.scenario)

	fixtureDir := filepath.Join(scenarioDir(h.scenario), "fixture")
	if _, err := os.Stat(fixtureDir); err != nil {
		h.t.Fatalf("unknown scenario %q: %v", h.scenario, err)
	}

	prewarmImages()

	h.ensureNetwork()

	h.initRepo()
	h.copyFixture(fixtureDir)

	if h.preCommitHook != nil {
		h.preCommitHook()
	}

	if h.selfUpdate {
		h.prepareSelfUpdateFixture()
	}

	h.RepoPush("e2e: initial fixture")

	h.logf("starting gitserver")
	h.startGitServer()

	if h.remoteContext {
		h.logf("starting remote Docker daemon")
		h.startRemoteDocker()
		h.writeDockerContextConfig()
	}

	pollPath := h.writePollConfig()
	h.pollConfig = pollPath

	if h.selfUpdate {
		h.logf("bootstrapping the self-managed daemon")
		h.startSelfBootstrap(pollPath)

		return
	}

	h.logf("starting daemon")
	h.startDaemon(pollPath)
}

// SignalDaemon sends a signal such as "SIGHUP" to the running doco-cd container.
func (h *Harness) SignalDaemon(signal string) {
	h.t.Helper()

	if h.daemon == nil {
		h.t.Fatal("doco-cd daemon is not running")
	}

	daemonID := h.daemon.GetContainerID()
	h.logf("sending %s to doco-cd container %s", signal, shortContainerID(daemonID))

	if _, err := h.docker.ContainerKill(h.ctx, daemonID, client.ContainerKillOptions{Signal: signal}); err != nil {
		h.t.Fatalf("send %s to doco-cd container: %v", signal, err)
	}
}

// KillAndRestartDaemon forcibly removes the daemon container, then starts a
// replacement with the same scenario data volume and poll configuration.
// The whileDown functions run when no daemon is running.
func (h *Harness) KillAndRestartDaemon(whileDown ...func()) {
	h.t.Helper()
	h.restartDaemon("SIGKILL", 10*time.Second, whileDown...)
}

// StopAndRestartDaemon is like KillAndRestartDaemon, but the daemon can shut down gracefully.
func (h *Harness) StopAndRestartDaemon(whileDown ...func()) {
	h.t.Helper()
	h.restartDaemon("SIGTERM", 30*time.Second, whileDown...)
}

func (h *Harness) restartDaemon(signal string, stopTimeout time.Duration, whileDown ...func()) {
	h.t.Helper()

	if h.daemon == nil {
		h.t.Fatal("doco-cd daemon is not running")
	}

	if h.pollConfig == "" {
		h.t.Fatal("doco-cd poll configuration is unavailable")
	}

	daemonID := h.daemon.GetContainerID()
	h.SignalDaemon(signal)

	h.WaitFor(stopTimeout, "doco-cd container stopped", func() bool {
		inspect, err := h.docker.ContainerInspect(h.ctx, daemonID, client.ContainerInspectOptions{})
		return err == nil && inspect.Container.State != nil && !inspect.Container.State.Running
	})

	if _, err := h.docker.ContainerRemove(h.ctx, daemonID, client.ContainerRemoveOptions{Force: true}); err != nil {
		h.t.Fatalf("remove stopped doco-cd container: %v", err)
	}

	h.daemon = nil

	for _, fn := range whileDown {
		fn()
	}

	h.logf("starting replacement doco-cd container")
	h.startDaemon(h.pollConfig)
}

func (h *Harness) startGitServer() {
	h.t.Helper()

	h.logf("building/reusing gitserver image")

	image, err := buildGitServerImageOnce()
	if err != nil {
		h.t.Fatalf("build gitserver image: %v", err)
	}

	h.logf("waiting for gitserver container startup")

	gitSrv, err := testcontainers.GenericContainer(h.ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:          image,
			Name:           h.containerName("gitserver"),
			Networks:       []string{h.net.Name},
			NetworkAliases: map[string][]string{h.net.Name: {"gitserver"}},
			HostConfigModifier: func(hc *container.HostConfig) {
				hc.Binds = append(hc.Binds, filepath.Join(h.workDir, "repos")+":/repos")
			},
			WaitingFor: wait.ForListeningPort("80/tcp").WithStartupTimeout(30 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		h.t.Fatalf("start gitserver: %v", err)
	}

	h.gitSrv = gitSrv
	h.logContainerStart("gitserver", gitSrv)
}

func (h *Harness) startDaemon(pollConfigPath string) {
	h.t.Helper()

	h.logf("building/reusing daemon image")

	image, err := buildDaemonImageOnce()
	if err != nil {
		h.t.Fatalf("build doco-cd image: %v", err)
	}

	h.logf("waiting for daemon healthcheck")

	var exposedPorts []string
	if h.apiKey != "" {
		exposedPorts = []string{daemonHTTPPort}
	}

	daemon, err := testcontainers.GenericContainer(h.ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        image,
			Name:         h.containerName("doco-cd"),
			Networks:     []string{h.net.Name},
			Env:          h.daemonEnv(),
			ExposedPorts: exposedPorts,
			Mounts: testcontainers.ContainerMounts{
				{Source: testcontainers.GenericVolumeMountSource{Name: h.dataVolume}, Target: "/data"},
			},
			HostConfigModifier: func(hc *container.HostConfig) {
				hc.Binds = append(hc.Binds,
					"/var/run/docker.sock:/var/run/docker.sock",
					pollConfigPath+":/config/poll.yaml:ro",
				)
				if h.contextConfigDir != "" {
					hc.Binds = append(hc.Binds, h.contextConfigDir+":/root/.docker:ro")
				}
			},
			WaitingFor: wait.ForExec([]string{"/healthcheck"}).
				WithStartupTimeout(60 * time.Second).
				WithPollInterval(500 * time.Millisecond),
		},
		Started: true,
	})
	if err != nil {
		h.logf("--- gitserver logs ---")
		h.dumpLogs(h.gitSrv)
		h.t.Fatalf("start doco-cd: %v", err)
	}

	h.daemon = daemon
	h.daemonEndpoint = ""
	h.logContainerStart("doco-cd", daemon)
}

// DaemonEndpoint returns the cached HTTP base URL of the doco-cd API.
// The first lookup retries if Docker does not report the published port.
func (h *Harness) DaemonEndpoint() string {
	h.t.Helper()

	if h.daemon == nil {
		h.t.Fatal("doco-cd daemon is not running")
	}

	if h.daemonEndpoint != "" {
		return h.daemonEndpoint
	}

	ctx, cancel := context.WithTimeout(h.t.Context(), 15*time.Second)
	defer cancel()

	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		endpoint, err := h.daemon.PortEndpoint(ctx, daemonHTTPPort, "http")
		if err == nil {
			h.daemonEndpoint = endpoint

			return endpoint
		}

		select {
		case <-ctx.Done():
			h.t.Fatalf("get daemon API endpoint: %v (last error: %v)", ctx.Err(), err)
		case <-ticker.C:
		}
	}
}

// daemonEnv returns the daemon container environment: the harness defaults
// with anything SetEnv added layered on top.
func (h *Harness) daemonEnv() map[string]string {
	env := map[string]string{
		"TZ":               "Etc/UTC",
		"LOG_LEVEL":        "debug",
		"POLL_CONFIG_FILE": "/config/poll.yaml",
		"DOCKER_CONFIG":    "/root/.docker",
	}

	maps.Copy(env, h.env)

	return env
}

func (h *Harness) startRemoteDocker() {
	h.t.Helper()

	networks := []string{h.net.Name}
	cmd := []string{"--host=tcp://0.0.0.0:2375"}

	// The cache needs Docker Hub at startup. Scenarios can pass without it, so a
	// failure is not fatal. The remote daemon then pulls from Docker Hub directly.
	mirror, err := ensureRegistryMirror(h.ctx)
	if err != nil {
		h.logf("WARNING: remote Docker daemon runs without the registry mirror: %v", err)
	} else {
		networks = append(networks, mirror.net.Name)
		cmd = append(cmd, "--registry-mirror="+registryMirrorURL)
	}

	h.logf("waiting for remote Docker API")

	remote, err := testcontainers.GenericContainer(h.ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:          docker.TestRemoteDockerImage,
			Name:           h.containerName("remote-docker"),
			Networks:       networks,
			NetworkAliases: map[string][]string{h.net.Name: {"remote-docker"}},
			Env:            map[string]string{"DOCKER_TLS_CERTDIR": ""},
			Cmd:            cmd,
			ExposedPorts:   []string{"2375/tcp"},
			HostConfigModifier: func(hc *container.HostConfig) {
				hc.Privileged = true
			},
			WaitingFor: wait.ForListeningPort("2375/tcp").
				WithStartupTimeout(90 * time.Second).
				WithPollInterval(500 * time.Millisecond),
		},
		Started: true,
	})
	if err != nil {
		h.t.Fatalf("start remote Docker daemon: %v", err)
	}

	host, err := remote.Host(h.ctx)
	if err != nil {
		_ = remote.Terminate(h.ctx)
		h.t.Fatalf("resolve remote Docker host: %v", err)
	}

	port, err := remote.MappedPort(h.ctx, "2375/tcp")
	if err != nil {
		_ = remote.Terminate(h.ctx)
		h.t.Fatalf("resolve remote Docker port: %v", err)
	}

	remoteDocker, err := client.New(
		client.WithHost("tcp://" + net.JoinHostPort(host, port.Port())),
	)
	if err != nil {
		_ = remote.Terminate(h.ctx)
		h.t.Fatalf("create remote Docker client: %v", err)
	}

	if _, err := remoteDocker.Ping(h.ctx, client.PingOptions{}); err != nil {
		_ = remoteDocker.Close()
		_ = remote.Terminate(h.ctx)
		h.t.Fatalf("ping remote Docker daemon: %v", err)
	}

	h.preloadRemoteImages(remoteDocker)

	h.remoteDaemon = remote

	h.remoteDocker = remoteDocker
	if h.remoteSwarm {
		if _, err := remoteDocker.SwarmInit(h.ctx, client.SwarmInitOptions{
			ListenAddr: "0.0.0.0:2377", AdvertiseAddr: "127.0.0.1",
		}); err != nil {
			h.t.Fatalf("initialize isolated Swarm manager: %v", err)
		}
	}

	h.logContainerStart("remote-docker", remote)
}

func (h *Harness) writeDockerContextConfig() {
	h.t.Helper()

	configDir := filepath.Join(h.workDir, "docker-config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		h.t.Fatalf("create Docker context config: %v", err)
	}

	cmd := exec.Command("docker", "--config", configDir, "context", "create", "remote",
		"--docker", "host=tcp://remote-docker:2375")
	if out, err := cmd.CombinedOutput(); err != nil {
		h.t.Fatalf("create remote Docker context: %v\n%s", err, out)
	}

	h.contextConfigDir = configDir
}

// prewarmImages starts both image builds in the background so repo, fixture
// and network setup overlap with them. Both are sync.OnceValues, so
// startGitServer/startDaemon reuse these results and still report any error.
func prewarmImages() {
	go func() { _, _ = buildGitServerImageOnce() }()
	go func() { _, _ = buildDaemonImageOnce() }()
	go func() { _, _ = buildPreloadArchiveOnce() }()
}

// buildPreloadArchive saves remotePreloadImages from the host daemon into a
// tar file once per test process. Scenarios load this file and do not read the
// host images again, because parallel scenarios can prune them from the host.
func buildPreloadArchive() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	dockerCli, err := client.New(client.FromEnv)
	if err != nil {
		return "", fmt.Errorf("create docker client: %w", err)
	}

	defer func() { _ = dockerCli.Close() }()

	if err := pullMissingImages(ctx, dockerCli, remotePreloadImages); err != nil {
		return "", err
	}

	archive, err := os.CreateTemp("", "doco-cd-e2e-preload-*.tar")
	if err != nil {
		return "", fmt.Errorf("create preload archive: %w", err)
	}

	path := archive.Name()
	preloadArchivePath.Store(&path)

	if err := saveImages(ctx, dockerCli, remotePreloadImages, archive); err != nil {
		_ = archive.Close()
		_ = os.Remove(path)

		return "", err
	}

	if err := archive.Close(); err != nil {
		_ = os.Remove(path)

		return "", fmt.Errorf("close preload archive: %w", err)
	}

	return path, nil
}

// pullMissingImages pulls the refs that are not present on the daemon.
func pullMissingImages(ctx context.Context, dockerCli *client.Client, refs []string) error {
	for _, ref := range refs {
		if _, err := dockerCli.ImageInspect(ctx, ref); err == nil {
			continue
		}

		resp, err := dockerCli.ImagePull(ctx, ref, client.ImagePullOptions{})
		if err != nil {
			return fmt.Errorf("pull %s: %w", ref, err)
		}

		err = jsonstream.ErrorReader(ctx, resp)
		_ = resp.Close()

		if err != nil {
			return fmt.Errorf("pull %s: %w", ref, err)
		}
	}

	return nil
}

// saveImages writes an image save of refs to dst. The save has no platform
// filter, so it keeps the image index. Swarm pins services to the index digest
// and pulls the image again if the remote daemon does not have that digest.
func saveImages(ctx context.Context, dockerCli *client.Client, refs []string, dst io.Writer) error {
	saved, err := dockerCli.ImageSave(ctx, refs)
	if err != nil {
		return fmt.Errorf("save images: %w", err)
	}

	defer func() { _ = saved.Close() }()

	if _, err := io.Copy(dst, saved); err != nil {
		return fmt.Errorf("save images: %w", err)
	}

	return nil
}

// removePreloadArchive deletes the preload archive if the test process created
// one.
func removePreloadArchive() {
	if path := preloadArchivePath.Load(); path != nil {
		_ = os.Remove(*path)
	}
}

// preloadRemoteImages loads the preload archive into the remote daemon. The
// load is best effort: a failure only logs a warning, and the remote daemon
// pulls the missing images on demand.
func (h *Harness) preloadRemoteImages(remoteDocker *client.Client) {
	h.t.Helper()

	path, err := buildPreloadArchiveOnce()
	if err != nil {
		h.logf("warning: build image preload archive: %v", err)

		return
	}

	if err := loadImageArchive(h.ctx, remoteDocker, path); err != nil {
		h.logf("warning: preload images into remote Docker daemon: %v", err)
	}
}

// loadImageArchive loads the image tar file at path into the daemon.
func loadImageArchive(ctx context.Context, dockerCli *client.Client, path string) error {
	// #nosec G304: path comes from buildPreloadArchive.
	archive, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open preload archive: %w", err)
	}

	defer func() { _ = archive.Close() }()

	loaded, err := dockerCli.ImageLoad(ctx, archive, client.ImageLoadWithQuiet(true))
	if err != nil {
		return fmt.Errorf("load images: %w", err)
	}

	defer func() { _ = loaded.Close() }()

	if err := jsonstream.ErrorReader(ctx, loaded); err != nil {
		return fmt.Errorf("load images: %w", err)
	}

	return nil
}

// buildGitServerImage builds the static gitserver image once for the test
// process; scenarios only create containers from the shared image.
func buildGitServerImage() (string, error) {
	image := gitServerImageName()
	cmd := exec.Command("docker", "build", "-t", image, filepath.Join(repoDir, "test", "e2e", "harness", "gitserver"))

	cmd.Env = append(os.Environ(), "DOCKER_BUILDKIT=1")

	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w\n%s", err, out)
	}

	return image, nil
}

func gitServerImageName() string {
	return fmt.Sprintf("doco-cd-e2e-gitserver:%d", os.Getpid())
}

// buildDaemonImage builds the doco-cd image from the working tree once per test
// process via the docker CLI (as opposed to testcontainers FromDockerfile,
// which drives the raw ImageBuild API) and returns its tag.
//
// The binary is compiled on the host and injected as the Dockerfile's `build`
// stage, so the image build skips the in-image Go compile: BuildKit's
// `--mount=type=cache` Go build cache is not exported by `--cache-to`, which
// made that compile a multi-minute, never-cached step on every CI run.
func buildDaemonImage() (string, error) {
	tag := daemonImageName()

	binDir, err := buildDaemonBinary()
	if err != nil {
		return "", err
	}

	defer func() { _ = os.RemoveAll(binDir) }()

	cmd := exec.Command("docker", daemonBuildArgs(tag, binDir)...) // #nosec G204 -- arguments are passed directly, never through a shell.

	cmd.Env = append(os.Environ(), "DOCKER_BUILDKIT=1")

	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w\n%s", err, out)
	}

	return tag, nil
}

// buildDaemonBinary compiles doco-cd and the healthcheck into a fresh directory
// for the platform the docker daemon runs containers on. The nobitwarden tag
// keeps the build CGO-free and mirrors the image build's DISABLE_BITWARDEN=true.
func buildDaemonBinary() (string, error) {
	binDir, err := os.MkdirTemp("", "doco-cd-e2e-bin-")
	if err != nil {
		return "", fmt.Errorf("create binary dir: %w", err)
	}

	cmd := exec.Command("go", "build",
		"-tags", "nobitwarden",
		"-ldflags", "-s -w -X github.com/kimdre/doco-cd/internal/config/app.Version=e2e",
		"-o", binDir,
		"./cmd/doco-cd",
		"./cmd/healthcheck",
	)
	cmd.Dir = repoDir

	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+daemonGoArch())

	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(binDir)

		return "", fmt.Errorf("build doco-cd binary: %w\n%s", err, out)
	}

	return binDir, nil
}

// daemonGoArch reports the GOARCH the docker daemon runs containers with, so
// the host build still produces a runnable binary when the host and the daemon
// differ (e.g. an arm64 host driving an amd64 daemon).
func daemonGoArch() string {
	out, err := exec.Command("docker", "version", "--format", "{{.Server.Arch}}").Output()
	if arch := strings.TrimSpace(string(out)); err == nil && arch != "" {
		return arch
	}

	return runtime.GOARCH
}

func daemonBuildArgs(tag, binDir string) []string {
	args := []string{"build"}

	if scope := os.Getenv("E2E_BUILD_CACHE_SCOPE"); scope != "" {
		args = []string{
			"buildx", "build",
			"--load",
			"--cache-from", "type=gha,scope=" + scope,
			"--cache-to", "type=gha,mode=max,scope=" + scope,
		}
	}

	args = append(args,
		"-t", tag,
		"--provenance", "false", // attestations are dead weight for a throwaway image
		"--build-arg", "DISABLE_BITWARDEN=true", // not exercised by e2e, and the host build is CGO-free
		"--build-context", "build="+binDir, // replaces the Dockerfile's Go build stage with the host-built binary
	)

	return append(args, repoDir)
}

func daemonImageName() string {
	return fmt.Sprintf("doco-cd-e2e:%d", os.Getpid())
}

func (h *Harness) writePollConfig() string {
	h.t.Helper()

	interval := h.pollInterval
	if interval == 0 {
		interval = 10 * time.Second
	}

	content := h.pollDocument
	if content == "" {
		content = fmt.Sprintf("- url: http://gitserver/%s.git\n  reference: refs/heads/main\n  interval: %s\n", h.scenario, interval)
		if h.pollTarget != "" {
			content += fmt.Sprintf("  target: %s\n", h.pollTarget)
		}
	}

	path := filepath.Join(h.workDir, "poll.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		h.t.Fatalf("write poll config: %v", err)
	}

	return path
}

func (h *Harness) containerName(component string) string {
	return "doco-cd-e2e-" + component + "-" + strings.TrimPrefix(filepath.Base(h.workDir), "doco-cd-e2e-")
}

func (h *Harness) teardown() {
	h.teardownInternal()
}

func (h *Harness) logf(format string, args ...any) {
	h.t.Logf("[e2e] "+format, args...)
}

func (h *Harness) logContainerStart(component string, c testcontainers.Container) {
	name := c.GetContainerID()

	inspect, err := c.Inspect(h.ctx)
	if err == nil && inspect != nil && inspect.Name != "" {
		name = strings.TrimPrefix(inspect.Name, "/")
	}

	h.logf("%s container: %s (%s)", component, name, shortContainerID(c.GetContainerID()))
}

func shortContainerID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}

	return id
}

func (h *Harness) teardownSuite() {
	h.teardownInternal()
}

func (h *Harness) teardownInternal() {
	h.teardownOnce.Do(func() {
		if h.daemon != nil {
			h.terminateContainer(h.daemon)
		}

		if h.selfUpdate {
			h.stopSelfLogCollector()
			h.cleanupSelfUpdate()
		}

		h.cleanupStacks()

		for _, hook := range h.teardownHooks {
			hook()
		}

		for _, volume := range h.volumes {
			if _, err := h.docker.VolumeRemove(h.ctx, volume, client.VolumeRemoveOptions{Force: true}); err != nil {
				h.logf("remove named volume %s: %v", volume, err)
			}
		}

		if h.remoteDocker != nil {
			_ = h.remoteDocker.Close()
		}

		if h.remoteDaemon != nil {
			h.terminateContainer(h.remoteDaemon)
		}

		if h.gitSrv != nil {
			h.terminateContainer(h.gitSrv)
		}

		if h.ociRegistry != nil && h.net != nil {
			if err := h.ociRegistry.detachFromNetwork(h.ctx, h.net.Name); err != nil {
				h.logf("detach OCI registry from network %s: %v", h.net.Name, err)
			}
		}

		if h.net != nil {
			_ = h.net.Remove(h.ctx)
		}

		_, _ = h.docker.VolumeRemove(h.ctx, h.dataVolume, client.VolumeRemoveOptions{Force: true})

		_ = os.RemoveAll(h.workDir)
	})
}

func (h *Harness) terminateContainer(container testcontainers.Container) {
	_ = container.Terminate(h.ctx, testcontainers.StopTimeout(e2eStopTimeout))
}

func (h *Harness) logFailure() {
	if h.t.Failed() {
		h.logf("--- daemon logs (last 100 lines) ---")
		h.dumpTailLogs(h.daemon, 100)

		if h.remoteDaemon != nil {
			h.logf("--- remote Docker logs (last 100 lines) ---")
			h.dumpTailLogs(h.remoteDaemon, 100)
		}
	}
}

func keepComponentsAcrossSuite() bool {
	return os.Getenv("E2E_KEEP_COMPONENTS_RUNNING") != "0"
}

func registerSuiteHarness(h *Harness) {
	suiteHarnessesMu.Lock()
	defer suiteHarnessesMu.Unlock()

	suiteHarnesses = append(suiteHarnesses, h)
}

func teardownSuiteHarnesses() {
	suiteHarnessesMu.Lock()

	harnesses := append([]*Harness(nil), suiteHarnesses...)
	suiteHarnesses = nil
	suiteHarnessesMu.Unlock()

	for i := len(harnesses) - 1; i >= 0; i-- {
		harnesses[i].teardownSuite()
	}
}
