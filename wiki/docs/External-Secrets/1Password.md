---
tags:
  - Advanced
  - Secrets
  - Configuration
---

# 1Password

!!! info
    The start time and memory usage of the doco-cd container, as well as the runtime of a job, can increase significantly when using this secret provider.

!!! tip "Using 1Password Connect Server"
    For improved performance and to avoid API rate limits in high-volume deployments, consider using [1Password Connect Server](1Password-Connect.md) instead of service account authentication.

## Environment Variables

To use 1Password, configure these variables for the `doco-cd` container

| Key                                  | Value                                                                                                                                                                                                                              |
|--------------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `SECRET_PROVIDER`                    | `1password`                                                                                                                                                                                                                        |
| `SECRET_PROVIDER_ACCESS_TOKEN`       | Access token of a service account, see [the docs](https://developer.1password.com/docs/service-accounts/security/) and [here](https://developer.1password.com/docs/sdks/setup-tutorial/#part-1-set-up-a-1password-service-account) |
| `SECRET_PROVIDER_ACCESS_TOKEN_FILE`  | Path to the file containing the service account token inside the container                                                                                                                                                         |

!!! tip "API Rate Limit"
    If you hit the API rate limit, you can also enable client-side caching for resolved secrets. See the [Client-Side Caching](#client-side-caching) section below for more details.

## Deployment configuration

Add a mapping/reference between the environment variable you want to set in the docker compose project/stack and the URI to the secret in 1Password.

See their docs for the correct syntax and how to get a secret reference of your secret: https://developer.1password.com/docs/cli/secret-reference-syntax/

A valid secret reference should use the syntax:
`op://<vault>/<item>/[section/]<field>`

To get a one-time password, append the `?attribute=otp` query parameter to a secret reference that points to a one-time password field in 1Password:
`op://<vault>/<item>/[section/]one-time password?attribute=otp`

!!! warning
    Machine accounts can only access vaults for which you have granted read permissions during creation. The default `Personal` vault can't be access by machine accounts!

### Example

For example in your `.doco-cd.yml`:

```yaml title=".doco-cd.yml"
name: myapp
external_secrets:
  DB_PASSWORD: "op://vault/item/field"
```

## Fetching all secrets of a path

Use [`external_secrets_paths`](index.md#fetching-secrets-in-bulk) to fetch every secret of a [1Password Environment](https://developer.1password.com/docs/environments/) or every field of a vault item at once.
The `path` uses one of these formats:

| Format                          | Fetches                                                  |
|---------------------------------|----------------------------------------------------------|
| `<environment>`                 | All secrets of the Environment with this name or ID      |
| `op://<vault>/<item>`           | All fields of the item                                   |
| `op://<vault>/<item>/<section>` | All fields in one section of the item                    |

```yaml title=".doco-cd.yml"
name: myapp
external_secrets_paths:
  - path: myapp-production            # 1Password Environment
  - path: op://Doco-CD/Database       # All fields of a vault item
    prefix: DB_
```

- A path that starts with `op://` is an item path. Every other path is the name or ID of an Environment.
- For an Environment, the variable name is built from the secret name. Hidden values are fetched too.
- For an item, the variable name is built from the field label. For example, the field `password` with the prefix `DB_` becomes `DB_PASSWORD`.
  Fields without a label and the notes of the item are skipped.
- Vault, item, and section can be names or IDs. If more than one vault, item, or section has the same name, the deployment fails. Use the ID instead.
  With service account authentication, archived items are ignored.
- The third segment of an item path selects a section, not a field. To fetch one field, add it to `external_secrets`.
- You can URL-encode the segments of an item path, for example `%2F` for a `/` in a name.
- Secret names and field labels must be unique inside one path. The deployment fails if two secrets have the same name.
- `recursive` has no effect.
- With [client-side caching](#client-side-caching), each path counts as one cache entry.

!!! warning "Environments need service account authentication"
    Grant the service account read access to each Environment that you use.
    [1Password Connect](1Password-Connect.md) cannot read Environments. With Connect, only item paths work.

## Client-Side Caching

Optional client-side caching[^1] reduces 1Password API calls when using service account authentication. Enable and configure caching with the following environment variables:

| Key                              | Type      | Value                                                                                                                            | Default |
|----------------------------------|-----------|----------------------------------------------------------------------------------------------------------------------------------|:--------|
| `SECRET_PROVIDER_CACHE_ENABLED`  | `boolean` | Enables in-memory caching for resolved secrets                                                                                   | `false` |
| `SECRET_PROVIDER_CACHE_TTL`      | `string`  | Cache TTL for resolved secrets as a [Go duration](https://pkg.go.dev/time#ParseDuration) string (for example: `30s`, `5m`, `1h`) | `5m`    |
| `SECRET_PROVIDER_CACHE_MAX_SIZE` | `number`  | Maximum number of secrets stored in cache before least-recently-used entries are evicted                                         | `100`   |

!!! warning "If the cache TTL is too long, secrets may become outdated."

[^1]: 
    Client-side caching can only be used with service account authentication. 
    When using [1Password Connect Server](1Password-Connect.md), client-side caching is automatically disabled because the Connect Server already handles caching for you.
