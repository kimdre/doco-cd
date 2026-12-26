---
tags:
  - Advanced
  - Secrets
  - Configuration
---

# Scaleway Secret Manager

## Environment Variables

To use Scaleway Secret Manager, you need to set the following environment variables:

!!! tip
    Create an API key for an IAM application, see https://www.scaleway.com/en/docs/iam/how-to/create-api-keys/

| Key                               | Value                                                           |
|-----------------------------------|-----------------------------------------------------------------|
| `SECRET_PROVIDER`                 | `scaleway_sm`                                                   |
| `SECRET_PROVIDER_REGION`          | Scaleway region of the secrets, e.g. `fr-par`                   |
| `SECRET_PROVIDER_PROJECT_ID`      | ID of the Scaleway Project that contains the secrets            |
| `SECRET_PROVIDER_ACCESS_KEY`      | Access key of an API key with access to Secret Manager          |
| `SECRET_PROVIDER_SECRET_KEY`      | Secret key of an API key with access to Secret Manager          |
| `SECRET_PROVIDER_SECRET_KEY_FILE` | Path to the file containing the secret key inside the container |

Set either `SECRET_PROVIDER_SECRET_KEY` or `SECRET_PROVIDER_SECRET_KEY_FILE`, not both.

!!! tip "Grant read-only access"
    Give the IAM application a policy with the `SecretManagerSecretAccess` permission set on the Project.

## Deployment configuration

Add a mapping/reference between the environment variable you want to set in the docker compose project/stack and the path and name of the secret in Scaleway Secret Manager.

The reference format is `[/path/]name[:revision]`:

- Without a path, the secret is read from the root folder (`/`).
- Without a revision, the latest enabled revision is used. A revision is a number, `latest` or `latest_enabled`.

```yaml title=".doco-cd.yml"
name: myapp
external_secrets:
  API_TOKEN: api-token                    # Secret "api-token" in the root folder
  DATABASE_PASSWORD: /myapp/db-password   # Secret "db-password" in the folder "/myapp"
  OLD_TOKEN: /myapp/token:3               # Revision 3 of the secret "token" in the folder "/myapp"
```

!!! note
    The value is returned as stored. A secret of a type other than `opaque`, for example `key_value`, is returned as a single JSON string.

## Fetching all secrets of a path

Use [`external_secrets_paths`](index.md#fetching-secrets-in-bulk) to fetch every secret of a folder at once.
The `path` is a folder of the Project. Use `/` for the root folder.

```yaml title=".doco-cd.yml"
name: myapp
external_secrets_paths:
  - path: /myapp/
    prefix: MYAPP_
    recursive: true
```

- With the path above, the secret `db-password` in the folder `/myapp` becomes `MYAPP_DB_PASSWORD`.
- With `recursive: true`, secrets in sub folders are included. Their variable names contain the sub folder name, for example `MYAPP_DB_PASSWORD` for the secret `password` in `/myapp/db`.
- The latest enabled revision of each secret is used. Secrets without an enabled revision are skipped and a warning with their name is logged.
- The IAM application needs the `SecretManagerReadOnly` permission set to list the secrets, in addition to `SecretManagerSecretAccess`.
