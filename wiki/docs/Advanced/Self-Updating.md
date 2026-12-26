---
tags:
  - Advanced
  - Deployment
---

# Self-Updating Doco-CD

doco-cd can deploy the stack that contains its own container, from a **single instance**. 
A push that changes the doco-cd compose file is a deployment like any other.

Set [`SELF_UPDATE_ENABLED`](../App-Settings.md#runtime-settings) to `true` (disabled by default).
With this setting disabled, a deployment that would replace this container is refused with an error rather than attempted.

When the doco-cd service itself is unchanged, doco-cd leaves its container in place instead of handing over.
A changed image digest, scale, network, volume mount name, or parent `service:` reference still hands over.
A managed volume whose data cannot be restored is refused.

!!! warning "Pin the image"
    Use `#!yaml image: ghcr.io/kimdre/doco-cd:<version>@sha256:<digest>` and let a bot such as Renovate open the bump. 
    With a moving tag like `latest`, doco-cd upgrades itself whenever the tag moves and a breaking change lands unreviewed.

A demo setup can be found in [`examples/self-updating`](https://github.com/kimdre/doco-cd/tree/main/examples/self-updating).

## Requirements

A doco-cd stack must be defined in the deploy repository with the following rules:

- The doco-cd service needs a restart policy (`always`, `unless-stopped` or `on-failure`).
  Crash recovery depends on Docker bringing the container back.
- It must run exactly one container: `scale` or `replicas` is not supported.
- An existing named volume's configuration or name cannot change during a self-update.
  Compose may replace the volume, but rollback cannot restore its data.
  Handle volume migrations separately, with a backup.
- The self stack must be on the default Docker context and must not come from an OCI source.
- Recreating a project network requires Docker's default `bridge` network. The
  applier stays on it while Compose recreates the project networks. Other
  self-updates do not use it.
- Give the service a `healthcheck`. Without one doco-cd falls back to running
  `#!sh doco-cd healthcheck` inside the new container, which is slower.
- Do not combine `#!yaml read_only: true` with secrets or configs that use an `environment` or `content` source.
  Compose can only write them into a writable root filesystem and refuses to start the container. Use a `file` source instead.
- Compose lifecycle hooks of the doco-cd service run during a self-update. `post_start` hooks run with both
  [strategies](#strategies), `pre_start` hooks only with `applier`.

!!! warning "Keep Docker socket proxies outside the self-updating project"
    If doco-cd accesses Docker through a socket proxy, run the proxy in a separate
    Compose project. Self-update deploys the other services in doco-cd's project
    before replacing doco-cd; Compose may recreate the proxy even when its
    configuration has not changed. That cuts off Docker API access and fails the
    deployment. **`depends_on` and restart policies do not prevent this.**

    For a Unix-socket proxy, share a named socket volume between the projects
    and declare it `#!yaml external: true` in both Compose files. Start the proxy before
    doco-cd and update it separately. The same lifecycle risk applies to TCP proxies.

## Bootstrap

!!! tip "If you already have an existing doco-cd instance, skip to [Migrating an existing instance](#migrating-an-existing-instance)."

The first container must already carry the labels of a managed stack, otherwise the running instance cannot recognize 
the stack as its own. Run the one-shot bootstrap once per host:

```sh title="Bootstrap script: bootstrap.sh"
--8<-- "examples/self-updating/bootstrap.sh"
```

It clones the repository, deploys every configured target once, and exits.
What remains is a doco-cd container created by the normal deploy path, 
with the correct `com.docker.compose.*` and `cd.doco.*` labels.
Replace the image reference when using a different release in the repository and the bootstrap script.

If a [sync window](Sync-Windows.md) blocks the bootstrap deployment, nothing is deployed. 
Doco-CD logs a warning with the blocking windows and the time they open and the bootstrap exits with a non-zero exit code. 
Run it again once the window allows it, or set [`manual_sync`](Sync-Windows.md#manual-deployments) on the blocking windows.

## Migrating an existing instance

An instance that is already running does not need the bootstrap. doco-cd recognizes its own stack
by the `com.docker.compose.project` and `com.docker.compose.service` labels of the running container,
so a takeover only requires the repository to describe the same compose project.

1. Recreate the running instance one last time, the way it was started:
    - Set the image to a release that supports self-update.
    - Set `#!ini SELF_UPDATE_ENABLED=true`, a restart policy and a healthcheck.
2. Add the doco-cd stack to the repository. `name` in `.doco-cd.yml` must equal the
   compose project name of the running container and the service name must match too.
   Otherwise the deploy creates a second doco-cd next to the running one.
3. In that compose file mount the same `data` volume as [`#!yaml external: true`](https://docs.docker.com/reference/compose-file/volumes/#external).
   A different volume starts the successor with an empty repository cache and journal.
   Keep the rest identical to what runs, so the takeover is the only change.
4. Push the changes to your deploy repository. The next time doco-cd does a deployment, it deploys the stack, 
   finds its own container in it and hands over to a successor created from the repository. 
   From then on the repository is the only source of truth.

With the [two-instance setup](#alternative-two-instances), remove the updater stack in the
same commit and enable self-update on the main instance only.

## API key migration

When upgrading from a version that uses `API_SECRET` or `API_SECRET_FILE`,
change the image and the API configuration in the same self-update commit:

1. Keep the legacy setting on the running predecessor. It needs that setting
   until the handover finishes.
2. In the successor's Compose configuration, remove both legacy variables
   completely and configure `API_KEYS` or `API_KEYS_FILE`. The new version
   refuses to start if a legacy variable is present, even when it is empty.
3. If clients must keep using the old key during the handover, include that
   value in the new list with the `full` role. Add separate lower-role
   keys as needed. Protect the list as a secret.
4. After the successor is healthy, migrate clients to their intended keys.
   When the old key is no longer needed, remove it in another self-update
   commit. A restart does not apply changes to the environment.

The predecessor and successor can overlap while each uses its own
configuration. If the upgrade fails, self-update restores the predecessor and
its legacy environment. To roll back after a completed upgrade, restore the
old image and its `API_SECRET` or `API_SECRET_FILE` configuration together.
See [REST API authentication](../Endpoints/REST-API.md#authentication) for
the list format and rotation steps.

## Strategies

[`SELF_UPDATE_STRATEGY`](../App-Settings.md#runtime-settings) selects how the container is replaced. 
The default `auto` uses `scale_out` unless the compose file rules it out.

### `scale_out` (no downtime)

1. Every other service in the stack deploys normally first.
2. doco-cd creates a **second** container from the new configuration and starts it. 
   The running instance keeps serving throughout.
3. The running instance waits for the new container to report healthy, bounded by the deploy config's `timeout`.
4. On success it finishes its in-flight work, records the handover on the data volume and waits to be stopped. 
   The new instance removes it, then sends the deployment notification and completes the check run or commit status.
5. On failure the new container is removed. Nothing else changed, and the running instance reports the failure
   and completes the check run or commit status with the failure outcome.

`scale_out` is impossible when the service sets `container_name`, publishes host ports, 
uses `#!yaml network_mode: host`, or when a project network must be recreated. 
Two containers cannot share a name or a host port. Drop both from the doco-cd service and reach the API through 
a reverse proxy on the compose network. Recreating a project network through the `applier` also briefly
interrupts other services attached to it and a failed update restores their previous state.

### `applier` (short restart)

doco-cd clones its own container into a throwaway container running `doco-cd apply-self`. 
The clone recreates the doco-cd service from outside, waits for health, and exits. 
If the new version never becomes healthy, the clone restores the previous container 
from a snapshot taken before the attempt. Whichever instance runs afterwards, the replacement or the restored one,
sends the deployment notification and completes the check run or commit status.

The clone and a restored doco-cd container use the previous values of secrets and configs from `environment` or `content` sources.
For custom targets outside `/run/secrets`, keep the path in the new Compose definition or point a `*_FILE` setting in the running container at it.
For this, a Docker socket proxy must allow `/containers/{id}/changes` (read) and `/containers/{id}/archive` (read and write).
If the proxy denies the file listing and the running container has a content digest label, doco-cd stops the update before replacing it.
Without that label, doco-cd logs a warning and continues without copying files.

!!! warning "Other services after a failed network change"
    If an update that recreates a project network fails, the clone also restores the other services attached to it.
    A restored service does not get its secrets and configs with an `environment` or `content` source back.
    Use a `file` source for them, or redeploy the stack after the rollback.

Expect a brief interruption while the replacement starts and becomes healthy. 
Webhook requests during the interruption may receive an 503 error. 
The next poll catches up with missed changes.

## Image pruning during Compose self-updates

With [`prune_images`](../Deploy-Settings.md#available-settings) enabled, the successor tries to remove the previous image only after a successful
handover and removal of the predecessor and applier containers. This keeps the image available for rollback.
Docker can retain the image if another container (even a stopped one) uses it or if it has multiple tags.
Pruning errors do not fail the update. Updates started by older versions that did not record the image ID
skip this step.

## Failure handling

Every Compose handover is journaled on the data volume, so a crash at any point is resolved on the next boot:
whichever instance comes up finishes the handover or reverses it.

The journal preserves the exact [reporting backend](../Git-Settings.md#commit-status-reporting) and, for native GitHub Checks, the original check-run target, without storing credentials.
For successful native checks, it also preserves the predecessor's deployment summary, so the finishing instance reports the original stack, target, revision, and detected changed services rather than rebuilding those details from its own configuration.
The finishing instance resolves its credentials and completes that original report even if its configuration sets `#!ini GIT_COMMIT_STATUS=false`.
Failed status posts retain the journal and retry in the background without blocking startup.
This also applies when rollback starts the restored container before the applier records its identity.
It must retain credentials and permissions for that backend. Older journals without a check-run target always finish legacy commit statuses, even when the finishing instance now uses GitHub App authentication; keep the App's **Commit statuses: Read and write** permission until those handovers finish.

A self-update that fails is recorded against that commit and **not retried** until a new commit arrives, 
so a broken version cannot loop. The reason appears in the logs and in the failure notification.

Docker restarts a crashing applier at most three times while the running instance still serves before the update fails. 
Once the running instance has handed over, Docker keeps restarting the applier until it finishes or
restores the previous container.

Once admission closes for a handover, new webhook and poll work is refused until service resumes. 
The predecessor waits for all in-flight deployments without a fixed timeout, so this can take longer than a few seconds. 
Webhook senders should retry requests that receive 503.

!!! note "Swarm"
    Swarm handles self-updates through rolling updates rather than the Compose strategies above.
    doco-cd updates its own service last and treats the expected shutdown as a handover.

    The replacement completes the original commit status or GitHub Check after the stack converges and it becomes healthy.
    Rollbacks, paused updates, and confirmation timeouts are reported as failures.
    Confirmation requires a compatible running doco-cd instance with Swarm manager access.
    Self-updates resolve network names to IDs before submitting the update to Swarm. Confirmation checks those same IDs.
    For handovers from older releases, doco-cd retries network lookups and tries to reconstruct the original task specification within the deployment timeout.
    Confirmation can still fail if Docker discarded task settings that cannot be reconstructed.

## Alternative: two instances

The older approach runs two instances that deploy each other: a **main** instance handling your deployments, 
and an **updater** instance whose only job is redeploying the main one. 
It still works and needs no `SELF_UPDATE_ENABLED`, at the cost of a second container, 
a second clone of every repository and a second scheduler to keep disabled.

```yaml title=".doco-cd.yml"
name: doco-cd-updater
reference: main
working_dir: ./doco-cd
compose_files:
  - compose.updater.yaml
force_recreate: true
```

```yaml title=".doco-cd.updater.yml"
name: doco-cd
reference: main
working_dir: ./doco-cd
compose_files:
  - compose.main.yaml
```

The updater polls with `#!yaml target: updater` and deploys the main instance. 
Set [`SCHEDULER_ENABLED`](../App-Settings.md) to `false` on the updater so both instances do not pick up the same scheduled jobs. 
If Docker reports a container name conflict during the handover, set `#!yaml force_recreate: true` for that stack or
remove the old container once by hand.
