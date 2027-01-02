---
tags:
  - Advanced
  - Docker
  - Swarm Mode
---

Doco-CD also supports [Docker Swarm mode](https://docs.docker.com/engine/swarm/), which allows you to manage a cluster of Docker engines as a single virtual engine. 
This is useful for deploying applications across multiple nodes and ensuring high availability.

If the Docker daemon is running in Swarm mode, doco-cd will detect this automatically and deploy deployments as Swarm stacks instead of simple Compose projects.

Set `swarm.enabled` in an individual deployment configuration to override this selection: `true` deploys a Swarm stack and `false` deploys a Compose project.
This lets both deployment types run through one doco-cd instance on the same Swarm manager. If omitted, auto-detection is used.

You can overwrite this globally to always deploy as Compose projects while running doco-cd in a Swarm environment by setting the `DOCKER_SWARM_FEATURES` environment variable to `false` (See the [Docker Settings](../Docker-Settings.md)).

The deployment happens the same way as with Docker Compose projects, see the [Deploy Settings](../Deploy-Settings.md)

## Ignored Compose options

If Swarm ignores a Compose option such as `build`, the deployment log lists the option name without its value.
Invalid fields still fail validation. Use `image` to specify an image that the nodes can pull.

## Replica count

Each deployment sets the replica count of a service to its `deploy.replicas` value.
To let an external tool, for example an autoscaler, control the replica count of a replicated service,
set the `cd.doco.deployment.preserve_replicas` service label to `true`.
See [Let an external tool control Swarm replicas](../Deploy-Settings.md#let-an-external-tool-control-swarm-replicas).

## Registry outages

On each deployment, doco-cd asks the registry for the current digest of every service image.
If this lookup fails and the image reference in the Compose file is unchanged, doco-cd keeps the image digest of the running service and logs a warning.
Unchanged services keep running, and other changes to a service roll out with the deployed image.
Lookups can fail because of an outage, a rate limit or expired credentials.

The fallback needs a deployed digest. It does not apply if another tool, for example `docker service update --image`, changed the service to another image than configured.
It also does not cover new services or services with a changed image reference, because their nodes must pull the image from the registry.

Without `force_image_pull`, doco-cd does not check for a newer image again until the next deployment of the stack.

## Rollout timeouts

If a rollout times out, the error includes the last available task counts for the service being checked.
For example, `0/1 tasks running: no suitable node` means Swarm could not place the task.
Check node availability, placement constraints and resource reservations with `docker node ls` and `docker service ps --no-trunc <service>`.

## Updates during a running update

If an update fails, `failure_action: rollback` restores the service configuration from before the last update.
Swarm keeps only this one configuration, even if the last update never finished.

A deployment or a [certificate rotation](../External-Secrets/Openbao.md#automatic-certificate-rotation) can start while Swarm still updates a service with `failure_action: rollback`, for example after the previous deployment timed out.
doco-cd then keeps the last good version as the rollback target:

- **New version:** doco-cd rolls back the running update first and then starts the new one. Swarm can briefly start tasks of the last good version in between.
- **Same version:** doco-cd does not start another update. It waits for the running one within the deployment `timeout`, and the deployment fails if Swarm rolls it back or if something else changes the service in the meantime.

This does not apply to the stack of doco-cd itself, or if the running update has another `failure_action`.

!!! warning
    Scaling or restarting a service during a running update still replaces the rollback target, also with `docker service scale` or the doco-cd API.
    Wait until the update is finished.

## Configs and Secrets

When deploying configs or secrets in Swarm mode, doco-cd will add a suffix to the name of configs and secrets. 
This suffix is a shortened SHA-256 hash of the config or secret content, which allows doco-cd to rotate them if their contents change.
After rotating, doco-cd prunes old versions of configs or secrets according to the configured retention.

How many old revisions are kept is configurable via:

- [Deploy config](../Deploy-Settings.md#swarm-settings): `swarm.config_retention` and `swarm.secret_retention`
- [Global config](../Docker-Settings.md#swarm-environment-variables): `DOCKER_SWARM_CONFIG_RETENTION` and `DOCKER_SWARM_SECRET_RETENTION`

Set retention to `-1` to disable automatic pruning for that scope and keep old revisions until you remove them manually.

For example, if you deploy a stack named `myapp` with a config named `db-settings` and the content of the config is `hello world`, doco-cd will create a config named `myapp_db-settings_a948904f` in the Swarm cluster.

If you later change the content of the config to `hello universe`, doco-cd will create a new config named `myapp_db-settings_0b5c6934`, redeploy the service/container with the new config and then prune older config revisions according to the configured retention.

### Values from variables and inline content

Besides `file`, Swarm stacks support these sources for top-level secrets and configs:

- `environment`: secrets and configs read the value from a variable.
- `content`: configs use the inline value.

doco-cd resolves the variable from the [deploy config](../Deploy-Settings.md) `environment`, the `env_files`
(default `.env`) and [external secrets](../External-Secrets/index.md).
SOPS-[encrypted](Encryption.md) dotenv files are decrypted before use.
doco-cd sends the value to the Swarm API from memory. It does not write a secret or config file for it.

Without an explicit `name`, the Swarm object is named `<stack>_<key>_<hash>`, where `<key>` is the key in the top-level `secrets` or `configs` section.
With an explicit `name`, the Swarm object is named `<name>_<hash>`.
When the value changes, the hash changes. doco-cd then creates a new object, updates the services that use it and prunes old revisions as described above.

By default, one stack manages each of these objects. Use a unique `name` for each stack, or let doco-cd name the object.
A deployment fails if it would take over an object already owned by another stack.
To use one object in several stacks, see [Shared secrets and configs](#shared-secrets-and-configs),
or provision the object separately and reference it with `external: true` in each stack.

!!! example "Swarm secret from a SOPS-encrypted dotenv file"
    Encrypt the dotenv file with SOPS:

    ```sh
    sops encrypt --age age1g3lcl... --input-type dotenv --output-type dotenv .env.plain > .env
    ```

    ```dotenv title=".env (before encryption)"
    DB_PASSWORD=some-secret-password
    ```

    ```yaml title="docker-compose.yml"
    services:
      app:
        image: myapp:latest
        secrets:
          - db_password
        configs:
          - source: app_settings
            target: /etc/app/settings.conf

    secrets:
      db_password:
        environment: DB_PASSWORD # Read from the decrypted .env file

    configs:
      app_settings:
        content: |
          log_level=info
    ```

    For a stack named `myapp`, doco-cd creates a secret named like `myapp_db_password_<hash>` and a config named like `myapp_app_settings_<hash>`.

!!! note
    - If a variable that a secret or config uses is not set, the deployment fails. The error names the variable but not a value.
    - `driver` cannot be combined with `environment` or `content`.
    - The hash in the name is a shortened SHA-256 hash of the value. Everyone who can list secrets or configs in the Swarm can read it.
      Use secret values that are hard to guess, because a short or common value can be found from its hash.

### Shared secrets and configs

Several stacks can use the same secret or config when it has the label `#!yaml cd.doco.swarm.shared: "true"`.
A shared object must meet these conditions:

- It uses an `environment` or `content` source. Objects from a `file` and `external` objects cannot be shared.
- It has an explicit `name`. All stacks that share the object use the same `name`.
  The `name` must not be `<stack>_<key>`, because that is the default name of the object in one stack.

!!! example "Secret shared by two stacks"
    Use this top-level `secrets` section in the Compose file of each stack:

    ```yaml title="docker-compose.yml"
    secrets:
      db_password:
        name: shared_db_password
        environment: DB_PASSWORD
        labels:
          cd.doco.swarm.shared: "true"
    ```

    If `DB_PASSWORD` has the same value in both stacks, both stacks use one secret named like `shared_db_password_<hash>`.

doco-cd names a shared object `<name>_<hash>`. Stacks reuse an existing object only if its full value and template driver match.
If the generated name matches but the value or template driver differs, deployment fails instead of reusing the wrong object.

doco-cd adds the label `#!yaml cd.doco.swarm.owner.<stack>: "true"` to a shared object for each stack that uses it.
A shared object does not get the `com.docker.stack.namespace` label of a stack.
The stack that creates the object sets its labels. Other stacks only add their owner label.

When the value changes in one stack, doco-cd creates a new object for that stack.
The other stacks continue to use the old object until their value changes too.

doco-cd prunes shared objects for each stack with the retention of that stack.
It keeps the revisions that the services of the stack use. A revision of the previous service spec also counts, so a rollback can still use it.
Retention keeps extra revisions only while the stack still declares the object as shared.
If the stack drops the definition, doco-cd releases its claim once neither service spec uses the revision.
When releasing a claim, doco-cd removes only the owner label of the stack.
It removes the object when no owner is left and no service uses it.
If a service still uses the object, doco-cd keeps it and tries again at the next prune of a stack that owns it.
A retention of `-1` disables this pruning.

When doco-cd destroys a stack, it removes the owner label of the stack from all its shared objects. The last owner removes the object.
Manage stacks that share objects with one doco-cd instance. Separate instances do not coordinate claims and removals.

To convert an object of one stack to a shared object, add the label in that stack and deploy it. Then add the object to the other stacks.
A deployment fails if it tries to share an object that another stack owns without the label.
To convert a shared object back, remove it from all other stacks first. Wait until pruning releases their claims, then remove the label from the remaining stack.

!!! warning
    `docker stack rm` does not remove shared objects, because they do not have the label of the stack.
    Destroy the stack with doco-cd, or remove the objects manually.

## Security options

`docker stack deploy` ignores the `security_opt` setting of a service.
doco-cd converts the supported entries to the privileges of the Swarm service.

These entries are supported. The value can follow a `=` or a `:`, like in Docker Compose:

| Entry                             | Effect                                                                                                                    |
|-----------------------------------|---------------------------------------------------------------------------------------------------------------------------|
| `seccomp=<path>`                  | Applies the seccomp profile from the JSON file.                                                                           |
| `seccomp=builtin`                 | Uses the seccomp default configured on each Swarm node.                                                                   |
| `seccomp=unconfined`              | Disables seccomp.                                                                                                         |
| `no-new-privileges[=true\|false]` | `true` prevents processes from gaining privileges. A bare entry means `true`. `false` leaves the daemon default in place. |
| `apparmor=unconfined`             | Disables AppArmor.                                                                                                        |
| `label=disable`                   | Disables SELinux labeling for the containers.                                                                             |
| `label=user:<user>`               | Sets the SELinux user of the containers.                                                                                  |
| `label=role:<role>`               | Sets the SELinux role of the containers.                                                                                  |
| `label=type:<type>`               | Sets the SELinux type of the containers.                                                                                  |
| `label=level:<level>`             | Sets the SELinux level of the containers, for example `s0:c100,c200`.                                                     |

```yaml
services:
  app:
    image: nginx:latest
    security_opt:
      - seccomp=./seccomp/app.json
      - no-new-privileges
```

doco-cd reads the seccomp profile and sends its content in the service spec, so the file does not have to exist on the Swarm nodes.
The profile must be a regular JSON file with a `defaultAction` field.

- A relative path is relative to the project directory. Absolute paths also work.
  doco-cd resolves `~` to the home directory inside the doco-cd container, not on the host.
  Use a path in the repository, or an absolute path that is mounted into the doco-cd container.
- Files in the repository are tracked like other project files.
  If the profile changes, doco-cd checks the affected services for redeployment.
  Swarm replaces their tasks when the profile sent to the service changes. Compose recreates the affected containers.
  doco-cd decrypts SOPS-[encrypted](Encryption.md) profiles before use.
- doco-cd does not track files outside the repository. They must be readable inside the doco-cd container.

If a key occurs more than once in the merged Compose configuration, all entries must be valid and the last one applies.
The `label` entries are an exception: doco-cd combines them into one SELinux context. If the same field occurs more than once, the last entry applies.

Unlike Compose, Swarm cannot use `seccomp=builtin` to override a custom daemon default.
To use the same profile on every node, set an explicit profile file.
On the next deployment check after an upgrade, doco-cd redeploys existing Swarm stacks that use `security_opt`.

!!! warning
    Swarm services do not support other entries, for example a named AppArmor profile, `label=filetype:<type>` or `systempaths`.
    doco-cd does not ignore them, because the service would then run with weaker isolation than the compose file requests.
    The deployment fails instead.

Swarm services support privileges since Docker Engine 25.0 (API version 1.44).
doco-cd fails the deployment if a service uses `security_opt` and the Swarm manager uses an older API version.
Use Docker Engine 25.0 or later on every node that can run these tasks.

## Removing orphan services

With `remove_orphans: true`, doco-cd checks external networks, prepares resources and converts the service definitions before removing old services.
If registry authentication is enabled, doco-cd also resolves credentials for all services before removing any orphans.
It removes orphans before submitting replacements so a renamed service can reuse a published port.
If listing or removing services fails, the deployment stops. Swarm does not undo earlier removals or resource creation.

## Image pruning

With `prune_images` enabled, doco-cd runs a global job on every node after a deployment.
It prunes dangling images and removes unused images whose only name is a single digest reference, which is how Swarm pulls service images.
Images that any container still uses, running or stopped, are kept, and so are images pulled within the last hour, which another deployment may be about to use.
Images that also have a tag or a digest reference in another repository are kept as well.

By default, the job uses the official Docker CLI image pinned to a multi-platform digest. Each node pulls the variant for its platform from the same image index.
To use another image, for example from a registry mirror, set [`DOCKER_SWARM_HELPER_IMAGE`](../Docker-Settings.md#swarm-environment-variables). The image needs `sh`, `awk`, `date` and the `docker` CLI. Make sure it supports all platforms in your Swarm.
Use a digest reference such as `image:tag@sha256:...` for reproducible pulls. If Swarm features are enabled, doco-cd warns at startup about overrides without a digest.
doco-cd sends credentials for the image's registry from its Docker config. If it cannot retrieve them, the job attempts an anonymous pull instead of reusing credentials from an earlier run.

Swarm keeps the containers of replaced tasks as task history so that a service can be rolled back, and those containers keep their images in use.
With the default task history limit of 5, the images a deployment replaced therefore stay on the nodes until Swarm drops the old tasks.
To free them on the next prune, lower the limit on a manager node:

```shell
docker swarm update --task-history-limit 1
```

`docker service rollback` still works with a lower limit or with `0`, because Swarm rolls back to the previous service spec and pulls its image again if it is no longer on the node, so the registry has to be reachable.

## Docker API Permissions

Swarm deployments need access to more Docker API resources than Compose deployments, namely
services, tasks, nodes, configs and secrets.

See [Docker API Permissions](Docker-API-Permissions.md) if you run doco-cd behind a Docker socket proxy.
