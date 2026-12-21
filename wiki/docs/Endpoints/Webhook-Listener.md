---
tags:
  - Reference
  - Endpoints
  - Webhook
---

# Webhook Listener

The webhook payload is expected to be in JSON format and must contain the payload from a [supported Git Provider](../index.md#supported-git-providers) or for a [OCI artifact](../Advanced/OCI/Webhooks.md).

The application listens for incoming webhooks on the `/v1/webhook` endpoint with the port specified by the `HTTP_PORT` environment variable, see [App Settings](../App-Settings.md#api-and-webhook-settings).
Set both [`HTTP_TLS_CERT_FILE`](../App-Settings.md#http-and-network-settings) and [`HTTP_TLS_KEY_FILE`](../App-Settings.md#http-and-network-settings) to serve the endpoint over HTTPS directly from doco-cd.

!!! info "Source URL Rewrites"
    Webhook deployments support rewriting git clone URLs to internal addresses via [`SOURCE_URL_REWRITES`](../Advanced/Source-URL-Rewrites.md). This is useful when the Git provider advertises a public URL in webhooks but doco-cd should clone via an internal network path.

## Authentication failures

Missing credentials and malformed payloads return `400`. Invalid signatures or tokens return `401`.
doco-cd logs and counts these rejections without creating a deployment run or sending a failure notification.

By default, after 10 authentication failures from one client IP in one minute, the instance rejects all webhooks from that IP across all targets with `429` until the window ends.
The window starts with the first failure. `Retry-After` gives the remaining time in seconds.

For example, these [app settings](../App-Settings.md#api-and-webhook-settings) allow 20 failures per five minutes and exempt one IPv4 address and one IPv6 network from the limit:

```ini
WEBHOOK_RATE_LIMIT=20
WEBHOOK_RATE_LIMIT_WINDOW=5m
WEBHOOK_RATE_LIMIT_ALLOWLIST=192.0.2.10,2001:db8:1::/48
```

Allowlisted clients still need a valid signature or token. The allowlist does not block other clients.
Behind a reverse proxy, configure `TRUSTED_PROXY_NETWORKS` and `TRUSTED_PROXY_HEADER` in [App Settings](../App-Settings.md#http-and-network-settings) so clients do not share the proxy's limit.

## Allow/deny trigger events

By default, all incoming webhooks are accepted and trigger deployments if they match a deployment configuration.
See [Webhook Filter](../Deploy-Settings.md#webhook-filter) for more granular control over which webhooks should trigger deployments.

Webhooks are automatic triggers and obey the deployment's [retry budget and delay](../Deploy-Settings.md#retry-settings).
Neither `#!ini wait=true` nor `#!yaml force_recreate: true` makes a webhook a manual retry.
When an unchanged failed release is suppressed by the retry delay or budget exhaustion, the attempt is skipped without marking that release successful.
Use a [REST API-triggered poll](REST-API.md#polling) or [MCP `trigger_poll`](MCP-Server.md#poll-input) for an explicit manual retry.

## Inline deployment configuration

Git webhooks automatically reuse inline deployments from matching [`POLL_CONFIG`](../Poll-Settings.md#inline-deploy-configs) entries. Matching uses the repository, reference, and webhook target. Short branch names such as `main` match their full `refs/heads/main` form.

If multiple poll entries match, their inline deployments are combined in configuration order. Deployment names must be unique within each Docker context.

!!! warning "Inline configuration overrides repository configuration"
    If a matching inline deployment exists, `.doco-cd.yml` in the repository is ignored. The inline and repository configurations are never merged. The webhook reads repository configuration files only when no inline poll entry matches.

## With custom Target

You can specify multiple deployment target configurations in a mono-repo style setup using the application's dynamic webhook path.
This allows you to deploy to different targets/locations from a single repository.

If a webhook payload gets sent to a custom path suffix `/v1/webhook/<custom_name>`, the application will look for
a deployment configuration file with the same pattern in its name `.doco-cd.<custom_name>.yaml`.

### Examples

| Webhook Target              | Deployment Config File        |
|-----------------------------|-------------------------------|
| `/v1/webhook`               | `.doco-cd.yaml`               |
| `/v1/webhook/gitea`         | `.doco-cd.gitea.yaml`         |
| `/v1/webhook/paperless-ngx` | `.doco-cd.paperless-ngx.yaml` |
| `/v1/webhook/my.server.com` | `.doco-cd.my.server.com.yaml` |

!!! note "Naming convention for nested config overrides"
    [Nested config overrides](../Deploy-Settings.md#nested-config-overrides) always use the standard [naming convention](../Deploy-Settings.md#deployment-configuration-file) (`.doco-cd.y(a)ml`), not the custom target name.

## Query Parameters

### `wait`

Webhooks trigger deployments asynchronously by default, meaning the application will respond immediately to the webhook request and process the deployment in the background.
Use the `wait=true` query parameter to make the application wait for the deployment to finish before responding.
This may increase response time, and some Git/SCM providers might time out the request if the deployment takes too long.
Even if the request times out, the deployment will still continue.

In async mode, the response contains a `job_id` that can be queried through the [Deployment Runs API](REST-API.md#deployment-runs) (requires REST API auth).

**Example:** `/v1/webhook?wait=true`
