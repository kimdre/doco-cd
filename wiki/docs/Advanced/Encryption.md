---
tags:
  - Setup
  - Advanced
  - Deployment
  - Secrets
---

# Encryption with SOPS

Doco-CD supports the encryption of sensitive data in your doco-cd app config and deployment files with [SOPS](https://getsops.io/).
age is the recommended key service, AWS KMS and other cloud key services work as well, see [below](#usage-with-sops-and-cloud-key-services).

## How doco-cd detects and decrypts encrypted files

When a deployment is triggered, doco-cd decrypts every SOPS-encrypted file in the source revision it just fetched, before the stack is deployed.
Decryption happens in doco-cd's own copy of the source, never in your repository.

Files and directories matched by `.gitignore` are skipped.
The following directories are always excluded: `.git`, `.github`, `.vscode`, `.idea`, and `node_modules`.

An encrypted file whose content did not change since an earlier revision takes the plaintext of that revision, as long as it is still present in the [artifact storage](../Reference/Artifact-Storage.md).
The key service is therefore only called for files that actually changed, which keeps the cost of a cloud key service low.

!!! note "Revoking a key does not take effect for unchanged files"
    A host that lost its key, or its access to the key service, still produces plaintext for files whose encrypted content did not change, from the copies it already holds.
    Re-encrypt the files, e.g. with `sops rotate` or `sops updatekeys`, so their content changes and the next revision needs the key again.

If doco-cd has no key for a file, it's left encrypted instead of failing the entire deployment.
This is intentional: a repository may legitimately contain secrets encrypted for someone else,
for example a repository with one doco-cd instance per environment, where each environment uses its own key.
These files are logged at `debug` level only, so they do not fill the log with warnings on every new revision.
Other decryption errors, for example a failed integrity (MAC) check, are logged as warnings.
If a deployment actually uses an encrypted file, the deployment fails at that point, naming the file.

If an included Compose file fails validation because it is still SOPS-encrypted, the error names the file and includes a diagnostic:

- `no SOPS key is configured`: see [Usage with SOPS and age](#usage-with-sops-and-age) or [Usage with SOPS and cloud key services](#usage-with-sops-and-cloud-key-services).
- `SOPS could not retrieve the data key`: check the recipients for the file and doco-cd's access to the key or key service.
- `decryption failed`: decryption failed for another reason, for example a failed integrity (MAC) check.
- `it was not decrypted when doco-cd fetched the source`: doco-cd can decrypt the file now.
  Check whether it is outside the source tree, matches `.gitignore`, or is in an excluded directory.
- `it was not decrypted when doco-cd loaded the remote reference`: doco-cd can decrypt the file now,
  but the file came from a remote `extends: file:` reference and is still encrypted in the cache.

The diagnostic does not change the file or continue the deployment.

Compose does not validate a file reached through `extends: file:`, and it reads only the `services` section of that file.
A still-encrypted extends file loads without an error and gives the service its encrypted values, for example `image: ENC[AES256_GCM,...]`.
If the loaded services contain SOPS-encrypted values, doco-cd follows the `extends: file:` chain of each service,
and fails the deployment with the same diagnostic for the first file that is still SOPS-encrypted.
The chain includes files from remote Git and OCI references. The diagnostic names the cached file and the remote reference that loaded it.
doco-cd decrypts the files of a remote Git reference when it fetches the repository, and does not decrypt the files of a remote OCI reference.
Compose cannot load fields such as `deploy.replicas`, `tty`, or `ports` when their values are encrypted strings, so the project fails to load before this check.
In that case, doco-cd reports the same diagnostic and appends the original Compose error.

Files a compose project references outside the repository (for example a bind mount pointing at an arbitrary host path) are decrypted as well,
when the project is loaded. For bind-mounted directories, all files inside are scanned recursively.

Detection is content-based: a file is treated as SOPS-encrypted if its content contains both `sops` and `ENC[`. No special file naming convention is required.

The format used for decryption is determined by file extension:

## Supported file formats

SOPS supports files in the following formats:

| Format      | Required file extension                             | Example                                    |
|-------------|-----------------------------------------------------|--------------------------------------------|
| YAML        | `.yaml` or `.yml`                                   | `example.yaml`                             |
| JSON        | `.json`                                             | `example.json`                             |
| Dotenv      | `.env`                                              | `example.env`                              |
| INI         | `.ini`                                              | `example.ini`                              |
| Binary/Text | _any other or none_</br>**Fallback/Default format** | `example.txt`</br>`example` (no extension) |

Getting the extension wrong won't prevent detection, but it will cause decryption to fail, so make sure encrypted files have the correct extension for their format.

## Usage with SOPS and age

!!! tip "I recommend to use [SOPS with age](https://getsops.io/docs/#encrypting-using-age) for encrypting your deployment files."

For this, you need to 

1. [Install age](https://github.com/FiloSottile/age?tab=readme-ov-file#installation) on your system 
2. Create a post-quantum age key pair.
   ```sh
   age-keygen -pq -o sops_age_key.txt
   ```
   The command prints the public key (`age1pq1...`). The secret key in the file starts with `AGE-SECRET-KEY-PQ-1`.
   Since age v1.4.0, `-pq` is the default. Older age versions from v1.3.0 need the flag.
   See [Migrate to post-quantum age keys](#migrate-to-post-quantum-age-keys) if you still use a classic key.
3. Encrypt your files with SOPS using the age **public** key, see [SOPS: Encrypting using age](https://getsops.io/docs/#encrypting-using-age).
    ```shell
    sops encrypt --age <age_public_key> test.yaml > test.enc.yaml
    ```
4. Set one of the following environment variables below for doco-cd to use the age key with SOPS:

    | Key                 | Type   | Description                                                                                            |
    |---------------------|--------|--------------------------------------------------------------------------------------------------------|
    | `SOPS_AGE_KEY`      | string | The age **secret** key (See the [SOPS docs](https://getsops.io/docs/#encrypting-using-age))            |
    | `SOPS_AGE_KEY_FILE` | string | The path inside the container to the file containing the age **secret** key (e.g. `/sops_age_key.txt`) |

    I recommend using the `SOPS_AGE_KEY_FILE` environment variable and mount the age secret key as a Docker secret.
    See the [example below](#doco-cd-configuration) for how to do this.

    !!! info
        For all available SOPS environment variables and configuration options, see the [SOPS documentation](https://getsops.io/docs/).

5. When triggering a deployment, doco-cd will automatically detect the SOPS-encrypted files and decrypt them using the provided age key.  
   It is important that you give your files the correct file extension, so that the correct file format is used during the decryption process.

!!! tip
    You can also encrypt only parts of a file and keep the rest in plaintext.
    See [Encrypting only parts of a file](https://getsops.io/docs/#encrypting-only-parts-of-a-file) in the SOPS docs for more information.

### Migrate to post-quantum age keys

!!! warning "Replace classic age keys with post-quantum keys"
    Classic age keys (`age1...` and `AGE-SECRET-KEY-1...`) use only X25519.
    A future quantum computer could break X25519 and decrypt files that an attacker stored today.
    Post-quantum keys (`age1pq1...` and `AGE-SECRET-KEY-PQ-1...`) combine ML-KEM-768 with X25519 and protect against this attack.
    age v1.4.0 generates post-quantum keys by default and marks the classic key functions as deprecated.

    Classic keys still work with doco-cd. You do not have to migrate at once, but you should plan it.

doco-cd supports post-quantum age keys since v0.67.1 (SOPS v3.12.0).
You also need age v1.3.0 or later and SOPS v3.12.0 or later on the computer where you encrypt files.

SOPS encrypts its data key once for each recipient.
Thus one file can have a classic and a post-quantum recipient at the same time, and you can migrate without downtime.

1. Create a new post-quantum key pair and note the public key:
    ```sh
    age-keygen -pq -o sops_age_key_pq.txt
    ```
    To show the public key again later, use `age-keygen -y sops_age_key_pq.txt`.

2. Add the new public key to all encrypted files. Keep the old recipient for now.
    ```sh
    sops rotate --in-place --add-age <new_age_public_key> secrets.enc.env
    ```
    If you use a [`.sops.yaml`](https://getsops.io/docs/#using-sops-yaml-conf-to-select-kms-pgp-and-age-for-new-files) file,
    add the new public key to the `age` recipients of your creation rules instead and run `sops updatekeys <file>` for each file.
    Commit and push the changes.

3. Give doco-cd the new secret key.
    Put both secret keys in the key file, one per line, so that doco-cd can decrypt all files during the migration:
    ```sh
    cat sops_age_key.txt sops_age_key_pq.txt > sops_age_key_migration.txt
    ```
    Mount this file with `SOPS_AGE_KEY_FILE`, or set both keys in `SOPS_AGE_KEY`, separated by a newline.
    Restart doco-cd and make sure that a deployment decrypts the files.

4. Remove the old public key from all encrypted files and rotate the data key:
    ```sh
    sops rotate --in-place --rm-age <old_age_public_key> secrets.enc.env
    ```
    If you use a `.sops.yaml` file, remove the old public key from the creation rules and run `sops updatekeys <file>`, then `sops rotate --in-place <file>`.
    Commit and push the changes.

5. Configure doco-cd with only the new secret key (`sops_age_key_pq.txt`) and restart it.
    Then delete the old secret key and the combined key file in a safe way.

!!! note
    The old key can still decrypt older revisions of the files in your Git history.
    If you think that the old secret key or a secret is compromised, change the secrets themselves as well.


## Usage with SOPS and cloud key services

doco-cd uses the SOPS Go library, so decryption is not limited to age.
SOPS reads the key metadata from each encrypted file and picks the matching key service, doco-cd needs no configuration for this.
What matters is how the credentials for that key service reach the doco-cd container: only environment variables, mounted files and the instance metadata service of the cloud VM are available.
There is no interactive login (`aws sso login`, `gcloud auth`, `az login`) inside the container.

!!! warning "At least one `SOPS_*` environment variable must be set"
    doco-cd only decrypts when a non-empty environment variable starting with `SOPS_` is set.
    Cloud key services don't need one for decryption itself, so set one as a marker, e.g. `SOPS_KMS_ARN`.
    Without it every deployment that uses an encrypted file fails with `SOPS secret key is not set`.

| Key service                                                                          | Credentials for doco-cd                                                                                                                                                        | Notes                                                                                  |
|--------------------------------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------------------------------------------------------------------------------------|
| [age](https://getsops.io/docs/usage/identities/age/)                                 | `SOPS_AGE_KEY` or `SOPS_AGE_KEY_FILE`                                                                                                                                          | See [above](#usage-with-sops-and-age)                                                  |
| [AWS KMS](https://getsops.io/docs/usage/identities/amazon-aws-kms/)                  | EC2 instance profile via IMDS, or `AWS_ACCESS_KEY_ID` + `AWS_SECRET_ACCESS_KEY`, or a mounted credentials file via `AWS_SHARED_CREDENTIALS_FILE`                               | `AWS_REGION` is required, see [example below](#example-with-aws-kms). Verified.        |
| [GCP KMS](https://getsops.io/docs/usage/identities/google-cloud-kms/)                | Service account attached to the VM via the metadata server, or a service account key via `GOOGLE_CREDENTIALS` (JSON content or path) / `GOOGLE_APPLICATION_CREDENTIALS` (path) | Not verified with doco-cd, follows from the SOPS credential chain                      |
| [Azure Key Vault](https://getsops.io/docs/usage/identities/azure-kms/)               | Managed identity of the VM via IMDS, or a service principal via `AZURE_TENANT_ID` + `AZURE_CLIENT_ID` + `AZURE_CLIENT_SECRET`                                                  | Not verified with doco-cd, follows from the SOPS credential chain                      |
| [HashiCorp Vault](https://getsops.io/docs/usage/identities/hashicorp-vault-openbao/) | `VAULT_TOKEN` (the Vault address is stored in the encrypted file)                                                                                                              | Token must be long-lived or renewed outside doco-cd. Not verified with doco-cd.        |
| [PGP](https://getsops.io/docs/usage/identities/pgp/)                                 | Legacy `secring.gpg` with an unprotected key, mounted under `GNUPGHOME`                                                                                                        | Not recommended: the image has no `gpg` binary, so only the pure Go OpenPGP path works |

Several recipients on one file are fine, e.g. KMS for humans and CI plus an age key for doco-cd.

### Example with AWS KMS

1. Encrypt your files with SOPS using the KMS key:
    ```shell
    sops encrypt --kms arn:aws:kms:eu-central-1:123456789012:key/<key_id> test.yaml > test.enc.yaml
    ```
2. Give the doco-cd host credentials that allow `kms:Decrypt` on that key.
   An EC2 instance profile (IAM role) is the least effort, static credentials via `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY` work as well.
3. Set the environment variables:

    ```yaml title="docker-compose.yml" hl_lines="3-5"
    services:
      app:
        environment:
          AWS_REGION: eu-central-1 # (1)!
          SOPS_KMS_ARN: arn:aws:kms:eu-central-1:123456789012:key/<key_id> # (2)!
    ```

    1. Required. The AWS SDK doesn't discover the region from instance metadata.
    2. Only the marker described above, the actual key ARN comes from the encrypted file.

!!! note "Instance profile from inside a container"
    The container reaches the instance metadata service through the Docker bridge network, which is one extra network hop.
    Set the hop limit of the instance to `2`, otherwise every decryption fails with a credentials error:
    ```shell
    aws ec2 modify-instance-metadata-options --instance-id <id> --http-put-response-hop-limit 2
    ```

## Example setup with SOPS and age

### Doco-CD configuration

Example of a `docker-compose.yml` file using SOPS with age:

Use the [docker-compose.yml](https://github.com/kimdre/doco-cd/blob/main/docker-compose.yml) as the base reference and add the following lines to it:

```yaml title="docker-compose.yml" hl_lines="3-6 8-11"
services:
  app:
    environment:
      SOPS_AGE_KEY_FILE: /run/secrets/sops_age_key # (1)!
    secrets:
      - sops_age_key

secrets:
  sops_age_key:
    file: sops_age_key.txt
```

1. Docker [Secrets](https://docs.docker.com/reference/compose-file/services/#secrets) are always mounted in the `/run/secrets/` directory if no target is specified

### App configuration with SOPS-encrypted values

To use encrypted values in the doco-cd app configuration, store secrets in encrypted text files and reference them with
`*_FILE` environment variables (for example, `GIT_ACCESS_TOKEN_FILE`).
Each variable should point to the encrypted file path inside the container.

!!! example "Encrypted Git access token"
    To use an encrypted Git access token, create a text file with the token and encrypt it with SOPS:
    ```bash
    printf "my-git-access-token" > git-access-token.txt
    sops encrypt --age age1pq1... git-access-token.txt > git-access-token.enc.txt
    ```

    Then set the `GIT_ACCESS_TOKEN_FILE` environment variable in your `docker-compose.yml` file to the encrypted file path:
    
    ```yaml title="docker-compose.yml" hl_lines="3-7 9-12"
    services:
      app:
        environment:
          GIT_ACCESS_TOKEN_FILE: /path/to/git-access-token
          GIT_AUTH_DOMAINS: "- domains: [github.com]" # hosts that receive the token
        secrets:
          - git_access_token
     
    secrets:
      git_access_token:
        file: git-access-token.enc.txt
    ```

### Deployment with a SOPS-encrypted file

First, I use my age public key from the previously generated key pair to encrypt my `secrets.env` file:

```dotenv title="secrets.env"
DB_PASSWORD=some-secret-password
```

Generate the encrypted file with SOPS:

```sh
sops encrypt --age age1pq1... secrets.env > secrets.enc.env
```

!!! tip "You can later edit the encrypted file in-place with"
    ```sh
    sops edit secrets.enc.env
    ```

Then, I set the encrypted file in my `docker-compose.yml` file:

```yaml title="docker-compose.yml"
services:
  app:
    env_file:
      - secrets.enc.env
```

When I now trigger a deployment, doco-cd will automatically decrypt the `secrets.enc.env` file using the provided age key 
and deploy the container with the environment variables in it.

!!! tip "Use the decrypted values as Compose secrets"
    Add the encrypted dotenv file to `env_files` in the [deploy config](../Deploy-Settings.md).
    A top-level secret can then read a value with the `environment` attribute:

    ```yaml title=".doco-cd.yml"
    name: myapp
    env_files:
      - secrets.enc.env
    ```

    ```yaml title="docker-compose.yml"
    services:
      app:
        image: myapp:latest
        secrets:
          - db_password

    secrets:
      db_password:
        environment: DB_PASSWORD
    ```

    This works for Docker (Standalone) and [Docker Swarm](Swarm-Mode.md#values-from-variables-and-inline-content) deployments.
    A service-level `env_file` does not set variables for top-level secrets.