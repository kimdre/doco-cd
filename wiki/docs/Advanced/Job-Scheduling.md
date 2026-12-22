---
tags:
  - Advanced
  - Deployment
  - Docker
  - Swarm Mode
---

# Job Scheduling

The built-in job scheduler allows you to run containers/services defined in your docker compose files as scheduled jobs based on cron-like schedules or predefined intervals.
This is useful for running periodic tasks such as backups, maintenance scripts, or any recurring workloads without needing an external scheduler.

!!! warning "Multiple doco-cd instances on the same Docker host"
    The scheduler discovers runnable jobs from Docker labels and is not scoped by deployment target or by a specific `.doco-cd.*.yaml` file.
    Two instances with the same scheduler ID (including no ID) can run the same job twice, even through different Docker contexts.
    [Assign jobs to distinct instances](#assigning-jobs-to-instances) or set [`SCHEDULER_ENABLED`](../App-Settings.md) to `false` on secondary or self-updater instances.

!!! info "Compose native `jobs:` are not scheduled yet"
    Docker Compose 5.8.0 and later can parse a top-level [`jobs:`](https://docs.docker.com/reference/compose-file/) element with `triggers.schedule`.
    Compose hands such jobs to the Docker Engine jobs extension. Native jobs are experimental and can change in later Docker releases.
    The extension needs Docker Engine 29.10.0 or later and is off by default.

    Doco-CD does not use the Engine jobs extension. It never registers native jobs with the Docker Engine, so a Compose file with a scheduled `jobs:` entry deploys like any other file.
    Doco-CD does not run native jobs on a schedule yet and logs a warning with the job names. Use the [service labels](#configuration) on this page to schedule jobs.

    Jobs that the Docker Compose CLI registered earlier stay on the Engine and keep their schedule while the Compose file still declares them.
    If you remove such a job from the Compose file, doco-cd removes it from the Engine on the next deployment when [`remove_orphans`](../Deploy-Settings.md) is `true`.
    A [destroy](../Deploy-Settings.md#destroy-settings) removes all registered jobs of the stack.
    To remove them earlier, run `docker compose down` for the project.

    In [Swarm mode](Swarm-Mode.md) the `jobs:` element is ignored and doco-cd logs a warning.

## Schedule formats

- [Cron expressions](https://pkg.go.dev/github.com/robfig/cron#hdr-CRON_Expression_Format) **without** seconds (`minute hour day-of-month month day-of-week`)
- [Predefined schedules](https://pkg.go.dev/github.com/robfig/cron#hdr-Predefined_schedules) like `@hourly`, `@daily`, `@weekly`, `@monthly`, `@yearly`
- [Intervals](https://pkg.go.dev/github.com/robfig/cron#hdr-Intervals) like `@every <duration>` (for example `@every 30m`)

!!! tip 
    Use an online cron expression generator like [crontab.guru](https://crontab.guru/) to create and validate cron expressions.

!!! example "Schedule examples"

    === "Every 15 minutes"
    
        === "Using cron expression"
    
            ```yaml title="docker-compose.yml"
            services:
              backup:
                image: example/backup:latest
                labels:
                  cd.doco.job.enabled: "true"
                  cd.doco.job.schedule: "*/15 * * * *"
            ```
    
        === "Using interval format"
    
            ```yaml title="docker-compose.yml"
            services:
              backup:
                image: example/backup:latest
                labels:
                  cd.doco.job.enabled: "true"
                  cd.doco.job.schedule: "@every 15m"
            ```
    
    === "Weekdays at 02:30"
    
        ```yaml title="docker-compose.yml"
        services:
          backup:
            image: example/backup:latest
            labels:
              cd.doco.job.enabled: "true"
              cd.doco.job.schedule: "30 2 * * 1-5"
        ```
    
    === "First day of month at midnight"
    
        === "Using cron expression"
    
            ```yaml title="docker-compose.yml"
            services:
              cleanup:
                image: example/backup:latest
                labels:
                  cd.doco.job.enabled: "true"
                  cd.doco.job.schedule: "0 0 1 * *"
            ```
    
        === "Using predefined schedule"
    
            ```yaml title="docker-compose.yml"
            services:
              cleanup:
                image: example/backup:latest
                labels:
                  cd.doco.job.enabled: "true"
                  cd.doco.job.schedule: "@monthly"
            ```

## Execution modes

The execution mode determines how scheduled jobs are run and managed by doco-cd and can be configured using the `cd.doco.job.execution_mode` label on the service.

!!! info "Scheduled jobs never run on deployment"
    Scheduled jobs only run when their [schedule](#schedule-formats) fires, never as a side effect of a (re)deployment.
    On deployment the job's service/container is prepared but left idle:

    - Docker (Standalone): the container is created but not started.
    - Docker Swarm: the service is deployed with `0` replicas (see the limitation for `global` restart-mode jobs below).

Changes to `cd.doco.job.*` labels trigger a redeployment even when a Swarm job service has `#!yaml deploy.replicas: 0`.
This updates the scheduler configuration without starting the job.

### `restart`

By default, scheduled jobs will be executed in `restart` mode, which means the service will be created on deployment 
and then re-/started at the scheduled time without being removed after completion.

!!! note "Docker (Standalone) Compose services"
    Scheduled services are started with their Compose service definition, so Compose-defined `secrets` and
    `configs` are applied when the job starts. Restart-mode services must have an effective scale of `1`; use
    [`one_off`](#one_off) for a multi-replica workload.

    For a stopped service with `pre_start` hooks, doco-cd prepares fresh hook runners before each execution
    without recreating the job's source container. This step pulls only missing images, even if the service
    sets a `pull_policy` such as `always`. A failed hook prevents the workload from starting and is
    retained for inspection. The next execution prepares fresh runners, so a failed hook can be retried.

    An already running container is restarted like with `docker compose restart`: its `pre_stop` hooks run
    before the restart and its `post_start` hooks run after it, but `pre_start` hooks do not run.
    A failed `pre_stop` hook cancels the restart. A failed `post_start` hook fails the execution, but the
    workload keeps running. See [Compose lifecycle hooks](Pre-Post-Deployment-Scripts.md#when-doco-cd-runs-lifecycle-hooks).

!!! warning "Docker Swarm `global` + `restart` limitation"
    In Docker Swarm, restart-mode scheduled jobs are deployed with `0` replicas so they do not run on deployment.
    `global` services cannot be scaled to `0` (a global service always runs one task per node), so a `global` service
    combined with `restart` mode **will** run on deployment. Use [`one_off`](#one_off) mode for global scheduled jobs instead.

!!! info "Docker Swarm replica drift"
    A restart-mode execution scales a replicated Swarm service to its intended replica count and leaves it there.
    Unchanged polls skip the service while it is idle at `0` replicas or still at the replica count of its last execution.
    Any other replica count is drift, and the next poll redeploys the service at `0` replicas.

### `one_off`

Alternatively, you can configure scheduled jobs to run in `one_off` mode, which means a new ephemeral container will
be created for each scheduled run and removed after completion and reporting.

!!! warning "`pre_start` hooks require `restart` mode"
    Docker Compose's one-off API does not execute [`pre_start` lifecycle hooks](Pre-Post-Deployment-Scripts.md#compose-lifecycle-hooks). doco-cd rejects standalone scheduled
    services that combine `one_off` with `pre_start`, both during deployment and before an execution.
    Use `#!yaml cd.doco.job.execution_mode: "restart"` if the workload needs these hooks. `post_start` hooks
    remain supported by Compose's one-off API.

!!! note
    You won't be able to see the container or its logs after the job has completed,
    so make sure to configure appropriate logging (e.g., log to a persistent file or logging service like [Loki](https://grafana.com/docs/loki/latest/)) 
    if you need to keep track of job runs and [notifications](Notifications.md) if needed.

For Compose jobs, the [scheduled-jobs API](../Endpoints/REST-API.md#scheduled-jobs) reports the active execution or
the most recent recorded one-off exit status, not an older exit status of the stopped source service container.
Exit results are kept in memory. When no result is available, the API falls back to the source container's state.

??? info "Recovery after forced termination"
    For `one_off` jobs, doco-cd labels the temporary container or Swarm service with the execution identity
    and retains it until its result has been reported, and it has been cleaned up. 
    It writes only the small finalization record needed to restore `stop_services` and avoid duplicate reporting to [`DATA_MOUNT_PATH`](../App-Settings.md#storage-settings).
    If doco-cd is forcibly terminated and recreated with the same data mount, the replacement adopts the labeled execution, 
    waits for it, enforces the remaining [job timeout](#job-timeout), restores dependencies, reports the result, and removes the artifact.


    !!! note "Duplicate notifications"
        This does not apply to `restart` mode. Notification delivery is best-effort at-least-once: a termination
        after a notification is sent but before it is recorded can result in a duplicate notification. Keep a
        single scheduler-enabled doco-cd instance per job.

??? info "`one_off` behavior in Docker Swarm"

    In Docker Swarm, `one_off` does **not** modify the source service mode permanently.
    Instead, doco-cd creates a temporary job service for each scheduled run, waits for completion,
    and removes that temporary service afterwards.
    The replicated source service stays at `0` replicas. A different count on the source is drift.
    
    This means the original service may still show `replicated`/`global` when inspected,
    while each one-off execution runs as a temporary `replicated-job`/`global-job` service.

    See also [Swarm `deploy.mode` configuration](#swarm-deploymode) for how the original service's deploy mode affects the temporary job service's deploy mode in one-off executions.

    **Behavior summary**
    
    | `cd.doco.job.execution_mode` | What doco-cd acts on | Service mode after run |
    |------------------------------|----------------------|------------------------|
    | `restart`                    | Existing service     | Unchanged              |
    | `one_off`                    | Temporary clone      | Source unchanged       |

## Configuration

??? example "How to set service labels in a docker compose file"
    To set service labels in a docker compose file, include them in the `labels` section of your service definition:

    ```yaml title="docker-compose.yml"
    services:
      app:
        image: ghcr.io/example/app:latest
        labels:
          cd.doco.job.enabled: "true"
          cd.doco.job.schedule: "@every 15m"
    ```

!!! note "Restart policy constraints"

    - Docker (Standalone): the effective `restart` policy must be unset or `no`. If you also set `deploy.restart_policy.condition`, it takes precedence over `restart`. Use `none` to disable restarts.
    - Docker Swarm: service `deploy.restart_policy.condition` must be unset or `none`

Use the following service labels to configure scheduled jobs:

| Label                               | Type    | Description                                                                                                                                                                                       | Default     |
|-------------------------------------|---------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-------------|
| `cd.doco.job.enabled`               | boolean | Enable scheduling for this service/container                                                                                                                                                      | `false`     |
| `cd.doco.job.instance`              | string  | Only the scheduler with the matching `SCHEDULER_INSTANCE_ID` discovers this job. | Deploying instance's ID |
| `cd.doco.job.schedule`              | string  | [Schedule format](#schedule-formats) to use                                                                                                                                                       |             |
| `cd.doco.job.wait_running_jobs`     | boolean | Override deploy-config-wide [`wait_running_jobs`](../Deploy-Settings.md#wait-for-running-scheduled-jobs-before-deployment) behavior for this job service during deployments                       | (inherit)   |
| `cd.doco.job.execution_mode`        | string  | [`restart`](#restart) (default behavior) or [`one_off`](#one_off) (ephemeral execution)                                                                                                           | `restart`   |
| `cd.doco.job.skip_running`          | boolean | Do not run the job if a previous scheduled run is still active/running                                                                                                                            | `false`     |
| `cd.doco.job.notify_on`             | string  | [Notification](Notifications.md) behavior for scheduled runs: `none`, `success`, `failure`, `all`                                                                                                 | `all`       |
| `cd.doco.job.swarm.replicas`        | integer | Number of completions/concurrency for swarm one-off jobs in `replicated` [deploy mode](#swarm-deploymode)                                                                                         | `1`         |
| `cd.doco.job.stop_services`         | string  | Comma-separated services to [temporarily stop during a job run](#temporarily-stop-services-during-a-job-run) (supports `service` and `project/service`; Swarm requires `execution_mode: one_off`) |             |
| `cd.doco.job.stop_services.timeout` | integer | Timeout in seconds when stopping `stop_services` targets; see [stop timeout behavior](#stop-timeout-behavior)                                                                                     | (see below) |
| `cd.doco.job.timeout`               | string  | Maximum runtime of a job run, as a Go duration (for example `30m` or `1h30m`); see [job timeout](#job-timeout) (Swarm requires `execution_mode: one_off`)                                         | (no limit)  |

### Assigning jobs to instances

Set [`SCHEDULER_INSTANCE_ID`](../App-Settings.md) to a unique value on each instance that shares a Docker daemon.
For example, set `#!ini SCHEDULER_INSTANCE_ID=production` on the instance that deploys your stack.
At deployment, doco-cd adds `#!yaml cd.doco.job.instance: production` to enabled Compose and Swarm jobs that omit the label.
You do not need to edit your Compose files. Without an instance ID, doco-cd adds no label.

An explicit label always takes precedence, even if it is empty. For example, to assign a job to `staging` instead:
Use service `labels`, not `deploy.labels`, even in Swarm mode.

```yaml hl_lines="4"
labels:
  cd.doco.job.enabled: "true"
  cd.doco.job.schedule: "@every 2h"
  cd.doco.job.instance: staging
```

IDs are case-sensitive.
An instance without an ID handles only jobs with a missing or empty ID. An instance with an ID ignores those jobs.
The same rules apply to listing and manually triggering jobs through REST and MCP.

If the assigned instance stops, no other instance takes over automatically.
For Compose jobs, the assigned instance needs the deployment source in its local cache.
Keep jobs that stop the same services on one instance. Instances do not coordinate `stop_services` with each other.

!!! warning "Migrating existing jobs"
    Upgrading without setting `SCHEDULER_INSTANCE_ID` leaves existing unlabeled jobs unchanged.
    Setting an ID does not relabel existing Docker objects. Until you redeploy, this instance skips unlabeled jobs and omits them from REST and MCP lists.
    On the first successful scan at startup, the scheduler logs a warning for each enabled job without an ID.
    Jobs assigned to another instance are skipped without a warning.

    1. Upgrade all instances first. Older versions ignore the label. Keep secondary schedulers disabled.
    2. Between scheduled runs, set the instance IDs and restart doco-cd. Redeploy each stack from its intended instance.
    3. Enable the remaining schedulers. Verify that each job appears on exactly one instance before its next run.

!!! note "Overlapping runs"
    `cd.doco.job.skip_running` prevents overlapping runs within the same doco-cd process. For Swarm
    `one_off` jobs, it also recognizes an active temporary execution left by a restarted process.
    It does not coordinate simultaneously triggered runs across multiple doco-cd instances that share
    the same Docker host.

### Swarm `deploy.mode`

When using Docker Swarm, you can configure the deploy mode for scheduled jobs using the `deploy.mode` field in your docker compose file.

The following mapping applies to scheduled runs in `one_off` mode:

- If the service uses `#!yaml deploy.mode: global`, the job run is created as `global-job`
- If the service uses `#!yaml deploy.mode: replicated` or does not specify a deploy mode, the job run is created as `replicated-job` with the number of completions/concurrency determined by the `cd.doco.job.swarm.replicas` label.

### Temporarily stop services during a job run

Use `cd.doco.job.stop_services` when a scheduled job needs a quiet window (for example, cold backups):

```yaml title="docker-compose.yml"
services:
  backup:
    image: ghcr.io/my-org/backup:1.2.3
    command: ["/backup.sh"]
    labels:
      cd.doco.job.enabled: "true"
      cd.doco.job.schedule: "0 2 * * *"
      cd.doco.job.execution_mode: "one_off"
      cd.doco.job.stop_services: "app,other-project/other-app"
```

Behavior:

- Before the job starts, listed services are stopped, and doco-cd waits until their containers/tasks have actually terminated.
- After the job finishes (success or failure), listed services are started again.
- `service` targets the same project/stack as the job.
- `project/service` targets another compose project (standalone) or stack (swarm).
- Standalone compose: the [Compose lifecycle hooks](Pre-Post-Deployment-Scripts.md#when-doco-cd-runs-lifecycle-hooks) of the listed services run like with `docker compose stop` and `docker compose start`.
  If a `pre_stop` hook fails, its container keeps running and the job does not run.

!!! info "Execution mode support"
    `cd.doco.job.stop_services` is supported in both execution modes for **standalone compose**:

    | Mode | Standalone | Swarm |
    |---|---|---|
    | `one_off` | ✅ | ✅ |
    | `restart` (default) | ✅ | ❌ |

    In Swarm mode, `restart` is not supported because doco-cd cannot detect when the job has finished.

!!! warning "Use service names, not container names"
    Values must reference the **compose service name** (the key under `services:`), **not** `container_name`.

!!! info "`depends_on` is not traversed automatically"
    Only explicitly listed services are stopped/started.
    If dependent services should also be paused, include them explicitly in `cd.doco.job.stop_services`.

!!! info "Swarm: global-mode services are skipped"
    Services deployed with `#!yaml deploy.mode: global` (or `global-job`) cannot be scaled to 0 replicas, so they are skipped with a warning instead of being stopped.

??? note "Concurrency and shared targets"
    While services are held stopped, doco-cd locks the job's own stack **and** every stack referenced by `cd.doco.job.stop_services`, so a concurrent deployment or another scheduled run cannot race with the reconciliation of those stacks. See [Deployments during a job run](#deployments-during-a-job-run) for how deployments handle a locked stack.

    If two scheduled jobs happen to list the same target service (e.g. two backup jobs sharing a cache), the target is only actually restarted once every job that stopped it has finished. It will not be brought back up prematurely while another job still needs it stopped.

??? note "Stop window is not drift"
    A service held stopped by a running job is doco-cd's own doing, so it is not treated as drift: reconciliation does not restart it, and a poll or webhook landing inside the stop window does not redeploy its stack because of the missing replicas. The suppression stays active for a short grace period after the service is started again. This also applies to the startup scan of reconciliation, which runs again on each poll or webhook. It does not restart held services or stopped containers that still report a stale `unhealthy` status.

#### Stop timeout behavior

By default, doco-cd honors each target's own configured shutdown grace period instead of a fixed timeout:

- **Standalone compose**: the container's [`stop_grace_period`](https://docs.docker.com/reference/compose-file/services/#stop_grace_period) is respected, letting the Docker engine apply it natively. If the target has no `stop_grace_period` configured, a default of 30 seconds is used.
- **Swarm**: the service's configured [`stop_grace_period`]([`stop_grace_period`](https://docs.docker.com/reference/compose-file/services/#stop_grace_period)), plus a small observation buffer, is used as the wait deadline so a long grace period is not treated as a timeout error prematurely. If unset, the default of 30 seconds is used.

Set `cd.doco.job.stop_services.timeout` to a positive number of seconds to control the stop operation:

- **Standalone compose**: overrides each target container's configured grace period.
- **Swarm**: overrides how long doco-cd waits for tasks to stop. Swarm still applies the grace period embedded in each running task; doco-cd cannot rewrite that period during shutdown.

```yaml title="docker-compose.yml"
services:
  backup:
    labels:
      cd.doco.job.enabled: "true"
      cd.doco.job.schedule: "0 2 * * *"
      cd.doco.job.execution_mode: "one_off"
      cd.doco.job.stop_services: "db"
      cd.doco.job.stop_services.timeout: "180"
```

### Job timeout

Set `cd.doco.job.timeout` to limit the runtime of each job run. The value is a [Go duration](https://pkg.go.dev/time#ParseDuration)
greater than zero, for example `90s`, `30m`, or `1h30m`. If the label is not set or is empty, a job run has no time limit.

```yaml title="docker-compose.yml"
services:
  backup:
    image: ghcr.io/my-org/backup:1.2.3
    restart: no
    labels:
      cd.doco.job.enabled: "true"
      cd.doco.job.schedule: "0 2 * * *"
      cd.doco.job.execution_mode: "one_off"
      cd.doco.job.timeout: "2h"
```

The timer starts when doco-cd starts the job workload. If the job uses [`stop_services`](#temporarily-stop-services-during-a-job-run),
the timer starts after these services have stopped. The restart of these services after the job is not part of the timeout.
The timeout includes workload preparation, such as image pulls, container or service creation, and lifecycle hooks.
Waiting for deployment locks before the run is not part of the timeout.

When a run exceeds the timeout, doco-cd stops the job gracefully:

- **Standalone compose**: doco-cd stops the job container. Docker sends the container's
  [`stop_signal`](https://docs.docker.com/reference/compose-file/services/#stop_signal) and kills the container
  after its [`stop_grace_period`](https://docs.docker.com/reference/compose-file/services/#stop_grace_period)
  (default: 10 seconds). The timeout stop does not run Compose `pre_stop` hooks.
- **Swarm**: doco-cd removes the temporary one-off job service. Swarm applies the service's `stop_grace_period`
  before it kills the task containers.

After the job has stopped, doco-cd restarts the `stop_services` targets. The run then fails with the error
`exceeded timeout of <timeout>`, which is also the run message in the [runs API](../Endpoints/REST-API.md#deployment-runs).
Like other failed runs, a timeout increments the `doco_cd_scheduled_run_errors_total` [metric](../Endpoints/Metrics.md)
and sends a failure [notification](Notifications.md) according to `cd.doco.job.notify_on`.
The timeout also applies to [manual job executions](#manual-job-execution).

| Mode                | `restart`                                    | `one_off` |
|---------------------|----------------------------------------------|-----------|
| Docker (Standalone) | Supported, doco-cd waits for the job to exit | Supported |
| Docker Swarm        | Not supported, the deployment fails          | Supported |

!!! note "Restart mode waits for the job to exit"
    Without a timeout or `stop_services`, a standalone `restart`-mode run ends when the container has started.
    With a timeout, doco-cd waits until the container exits, so the run result is the exit status of the job.
    Deployments of the same stack do not start until the run finishes. See [Deployments during a job run](#deployments-during-a-job-run).
    doco-cd cannot detect when a restart-mode Swarm service completes, so it cannot limit its runtime.
    A Swarm job with a timeout must use `#!yaml cd.doco.job.execution_mode: "one_off"`. Otherwise, the
    deployment fails, and an already deployed job is listed as invalid with a `schedule_error`.

!!! info "Timeout after a doco-cd restart"
    The temporary container or service of a `one_off` run carries the timeout label. If doco-cd
    [recovers](#one_off) such a run after a restart, the timer counts from the start of the workload, not from the
    recovery, so doco-cd applies only the remaining time. A run with an expired deadline is stopped immediately.
    A run that finished while doco-cd was down reports its own result, even if it ran longer than the timeout.

    `restart`-mode runs are not recovered, so doco-cd does not enforce their timeout across a restart.

## Deployments during a job run

A scheduled run locks its stack until the run finishes. With [`stop_services`](#temporarily-stop-services-during-a-job-run),
the run also locks every stack that it stops. A long `one_off` job can hold the lock for hours.
The lock keeps a deployment from changing the stack while the job uses it.

The operation controls what happens when the stack is locked:

| Operation                                                                                                                     | Behavior                                                                                   |
|-------------------------------------------------------------------------------------------------------------------------------|--------------------------------------------------------------------------------------------|
| [Polls](../Poll-Settings.md), including polls triggered through the [REST API](../Endpoints/REST-API.md#polling) or MCP       | Skip the stack at once and try it again on the next poll. Other stacks continue to deploy. |
| Reconciliation redeploys and removal of obsolete auto-discovered stacks                                                       | Skip the stack. A later poll or event tries again.                                         |
| [Webhooks](../Git-Settings.md)                                                                                                | Wait until the run finishes, then deploy the stack. Shutdown of doco-cd cancels the wait.  |
| [Compose project actions](../Endpoints/REST-API.md#compose-projects) of the REST API and MCP, for example `stop` or `restart` | Wait until the run finishes or the request is canceled.                                    |

Deployments take the stack lock before pre-deploy checks. A webhook that waits for the lock does not use a
concurrency slot. If a poll skips a locked stack, reconciliation keeps using the last deployed revision.

The temporary container of a running `one_off` job is not a replica of its source service.
doco-cd ignores it when it compares the deployed state with the repository, so a running job does not cause a redeployment.

!!! note
    The [`wait_running_jobs`](../Deploy-Settings.md#wait-for-running-scheduled-jobs-before-deployment) setting
    does not change this behavior. doco-cd checks it only after the deployment has the stack lock.

## Examples

=== "Prune swarm nodes"

    Prune Docker system every hour on all swarm nodes using a global one-off job service

    ```yaml title="docker-compose.yml"
    services:
      prune:
        image: docker:latest
        command: ["docker", "system", "prune", "-f"]
        volumes:
          - "/var/run/docker.sock:/var/run/docker.sock"
        deploy:
          mode: global
          restart_policy:
            condition: none
        labels:
          cd.doco.job.enabled: "true"
          cd.doco.job.schedule: "@hourly"
          cd.doco.job.execution_mode: "one_off"
    ```

=== "Backup"

    Run a backup script every day at 02:00, but skip if the previous run is still active

    ```yaml title="docker-compose.yml"
    services:
      backup:
        image: ghcr.io/my-org/backup:1.2.3
        command: ["/backup.sh"]
        restart: no
        labels:
          cd.doco.job.enabled: "true"
          cd.doco.job.schedule: "0 2 * * *"
          cd.doco.job.skip_running: "true"
    ```

## Timezone

Scheduled jobs are triggered based on the timezone of the doco-cd instance, which is determined by the `TZ` environment variable or defaults to UTC if not set.
You can find a list of all possible timezone values on [timeie](https://timeie.com/) and [wikipedia](https://en.wikipedia.org/wiki/List_of_tz_database_time_zones).

## Daylight saving time (DST)

When DST changes occur in the configured [timezone](#timezone), scheduled jobs will adjust accordingly:

- If a scheduled time is skipped due to DST (e.g., clocks move forward), the job will not run at that time.
- If a scheduled time occurs twice due to DST (e.g., clocks move backward), the job will run at both occurrences of that time.

## Manual job execution

Scheduled jobs can also be triggered manually outside their schedule by using the [`Run Job` API endpoint](../Endpoints/REST-API.md#scheduled-jobs) or the [MCP server `trigger_scheduled_job` tool](../Endpoints/MCP-Server.md#available-tools).

Manual execution does not consume or reschedule the next scheduled occurrence. For Compose `one_off` jobs, the job API reports the latest temporary execution's result even when the source container has never started and remains `created`.
