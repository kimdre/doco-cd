---
tags:
  - Advanced
  - Secrets
  - Configuration
---

# Infisical

## Environment Variables

To use Infisical, you need to set the following environment variables:

| Key                                  | Value                                                                                                                                                    |
|--------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------|
| `SECRET_PROVIDER`                    | `infisical`                                                                                                                                              |
| `SECRET_PROVIDER_SITE_URL`           | The URL of the Infisical site (e.g. `https://app.infisical.com`, `https://eu.infisical.com` or your self-hosted instance URL)                            |
| `SECRET_PROVIDER_CLIENT_ID`          | The Client ID of a machine account, see the docs for [machine accounts](https://infisical.com/docs/documentation/platform/identities/machine-identities) |
| `SECRET_PROVIDER_CLIENT_SECRET`      | The Client Secret of a machine account ([Universal Auth](https://infisical.com/docs/documentation/platform/identities/universal-auth))                   |
| `SECRET_PROVIDER_CLIENT_SECRET_FILE` | Path to the file containing the client secret inside the container                                                                                       |

## Deployment configuration

Add a mapping/reference between the environment variable you want to set in the docker compose project/stack and the reference to the secret in Infisical.

A valid secret reference should use the syntax:
`projectId:env:[/some/path/]key`

!!! warning
    Machine accounts can only access projects for which you have granted read permissions.
    When using [Infisical secret references][infisical-secret-reference-docs],
    the machine identity also needs read access to every referenced secret and its environment and folder.

### Example

For example in your `.doco-cd.yml`:

```yaml title=".doco-cd.yml"
name: myapp
external_secrets:
  TEST_PASSWORD: 0db45926-c97c-40d4-a3aa-fefd5d5fb492:dev:DATABASE_URL
  OTHER_PASSWORD: "0db45926-c97c-40d4-a3aa-fefd5d5fb492:dev:/Test/Sub/TEST_SECRET"
  USERNAME: 0db45926-c97c-40d4-a3aa-fefd5d5fb492:dev:Test/Sub/TEST_SECRET
```

## Fetching all secrets of a path

Use [`external_secrets_paths`](index.md#fetching-secrets-in-bulk) to fetch every secret in an Infisical environment or folder at once.
The `path` uses the same syntax as a secret reference, without the key:

`projectId:env:[/some/path/]`

```yaml title=".doco-cd.yml"
name: myapp
external_secrets_paths:
  - path: 0db45926-c97c-40d4-a3aa-fefd5d5fb492:prod:/myapp/
    prefix: MYAPP_
    recursive: true
```

- Without a folder, the root folder (`/`) of the environment is used.
- With `recursive: true`, secrets in sub folders are included. Their variable names contain the sub folder name, for example `MYAPP_SUB_KEY` for the secret `KEY` in `/myapp/sub/`.
- [Infisical secret references][infisical-secret-reference-docs] in values are expanded by Infisical. Imported local references such as `${DB_HOST}` resolve against the destination folder first, matching the Infisical UI. If a value still contains a reference expression afterwards, the deployment fails, as described [below](#infisical-secret-references).
- The machine identity needs read access to the folder and to the secrets in it.

## Infisical secret references

You can reference other Infisical secrets, including imported secrets, in a secret's value, see their [documentation][infisical-secret-reference-docs].
Define expressions such as `${DB_HOST}` in the value stored in Infisical, not in the `external_secrets` locator.

For example, an Infisical secret named `DATABASE_URL` can contain:

```text
postgres://${DB_HOST}/myapp
```

The `.doco-cd.yml` file continues to identify that secret using the doco-cd
locator format:

```yaml title=".doco-cd.yml"
external_secrets:
  DATABASE_URL: 0db45926-c97c-40d4-a3aa-fefd5d5fb492:prod:DATABASE_URL
```

Infisical resolves `${DB_HOST}` server-side before doco-cd injects `DATABASE_URL` into the Compose project.
When a folder imports secrets from another environment, a local reference such as `${DB_HOST}` is resolved against the destination folder first and only then against the import source.
This is the same relative resolution the Infisical UI uses.

!!! warning "Validate reference permissions"
    Infisical secret-reference expansion requires access to every secret in the reference chain. 
    Missing permissions fail the request outright (doco-cd surfaces this as an error).
    If a referenced secret doesn't exist (wrong key, wrong path, or deleted), Infisical's server 
    leaves the literal placeholder (e.g. `${DB_HOST}`, `${dev.DB_HOST}`, `${prod.frontend.DB_HOST}` 
    or the cross-project `${@project-slug.prod.DB_HOST}`) 
    untouched in the returned value instead of failing the request. 
    Since the SDK does not expose a separate "fully resolved" status for this case, doco-cd inspects the returned value 
    itself and fails the deployment if it still contains a reference expression, rather than injecting the unresolved 
    placeholder text. Validate the referenced secret's key, path, and environment in Infisical before deployment.

## Combining both interpolation layers

[`INTERPOLATE_EXTERNAL_SECRETS`](../External-Secrets/index.md#with-interpolation) applies only to the locator in `.doco-cd.yml`.
Infisical secret references apply later, inside the value fetched from Infisical. 

For example:

```yaml title=".doco-cd.yml"
external_secrets:
  DATABASE_URL: "0db45926-c97c-40d4-a3aa-fefd5d5fb492:${PROJECT_STAGE:-prod}:DATABASE_URL"
```

With `INTERPOLATE_EXTERNAL_SECRETS=true`, doco-cd first uses `PROJECT_STAGE` to select the Infisical environment. 
Infisical then retrieves `DATABASE_URL` from that environment and expands references such as `${DB_HOST}` in its stored value.

[infisical-secret-reference-docs]: https://infisical.com/docs/documentation/platform/secret-reference