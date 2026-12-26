package scalewaysecretmanager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	secret "github.com/scaleway/scaleway-sdk-go/api/secret/v1beta1"
	"github.com/scaleway/scaleway-sdk-go/scw"
)

const Name = "scaleway_sm"

// latestEnabled is the revision used when a secret reference does not pin one.
const latestEnabled = "latest_enabled"

var ErrInvalidSecretReference = errors.New("invalid secret reference")

// revisionPattern matches the revisions Scaleway accepts. The SDK puts the revision into
// the request URL as it is, so other values must not reach it.
var revisionPattern = regexp.MustCompile(`^(latest|latest_enabled|\d+)$`)

type secretClient interface {
	AccessSecretVersion(req *secret.AccessSecretVersionRequest, opts ...scw.RequestOption) (*secret.AccessSecretVersionResponse, error)
	AccessSecretVersionByPath(req *secret.AccessSecretVersionByPathRequest, opts ...scw.RequestOption) (*secret.AccessSecretVersionResponse, error)
	ListSecrets(req *secret.ListSecretsRequest, opts ...scw.RequestOption) (*secret.ListSecretsResponse, error)
}

type ValueProvider struct {
	client    secretClient
	projectID string
}

// NewValueProvider creates a Scaleway Secret Manager value provider.
// The region and project of the configuration are the defaults of every request.
func NewValueProvider(cfg *Config) (*ValueProvider, error) {
	client, err := scw.NewClient(
		scw.WithAuth(cfg.AccessKey, cfg.SecretKey),
		scw.WithDefaultRegion(scw.Region(cfg.Region)),
		scw.WithDefaultProjectID(cfg.ProjectID),
	)
	if err != nil {
		return nil, fmt.Errorf("create Scaleway client: %w", err)
	}

	return &ValueProvider{client: secret.NewAPI(client), projectID: cfg.ProjectID}, nil
}

// GetSecret retrieves a Scaleway secret by its path and name and an optional revision.
func (p *ValueProvider) GetSecret(ctx context.Context, ref string) (string, error) {
	path, name, revision, err := parseSecretReference(ref)
	if err != nil {
		return "", fmt.Errorf("get secret %q: %w", ref, err)
	}

	version, err := p.client.AccessSecretVersionByPath(&secret.AccessSecretVersionByPathRequest{
		SecretPath: path,
		SecretName: name,
		Revision:   revision,
	}, scw.WithContext(ctx))
	if err != nil {
		return "", fmt.Errorf("get secret %q: %w", ref, err)
	}

	return string(version.Data), nil
}

// GetSecretsByPath retrieves the latest enabled revision of all secrets in a folder of the project.
// The path "/" selects the root folder. With recursive set, secrets of all sub folders are
// included and their names contain the relative folder (for example "sub/name").
// Secrets without an enabled revision are skipped with a warning.
func (p *ValueProvider) GetSecretsByPath(ctx context.Context, path string, recursive bool) (map[string]string, error) {
	folder := "/" + strings.Trim(path, "/")

	// Scaleway filters by exact path only, so a recursive read lists the project and filters here.
	req := &secret.ListSecretsRequest{ProjectID: &p.projectID}
	if !recursive {
		req.Path = &folder
	}

	list, err := p.client.ListSecrets(req, scw.WithContext(ctx), scw.WithAllPages())
	if err != nil {
		return nil, err
	}

	prefix := strings.TrimSuffix(folder, "/") + "/"
	out := make(map[string]string)

	for _, s := range list.Secrets {
		fullName := strings.TrimSuffix(s.Path, "/") + "/" + s.Name

		name, ok := strings.CutPrefix(fullName, prefix)
		if !ok {
			continue
		}

		version, err := p.client.AccessSecretVersion(&secret.AccessSecretVersionRequest{
			SecretID: s.ID,
			Revision: latestEnabled,
		}, scw.WithContext(ctx))
		if _, notFound := errors.AsType[*scw.ResourceNotFoundError](err); notFound {
			slog.Warn("skipping secret without an enabled revision", slog.String("secret", fullName))

			continue
		}

		if err != nil {
			return nil, fmt.Errorf("get secret %q: %w", fullName, err)
		}

		out[name] = string(version.Data)
	}

	return out, nil
}

// parseSecretReference parses a secret reference with the format "[/path/]name[:revision]".
// Without a path, the root folder is used. Without a revision, the latest enabled one is used.
func parseSecretReference(ref string) (path, name, revision string, err error) {
	ref, revision, pinned := strings.Cut(ref, ":")
	if !pinned {
		revision = latestEnabled
	}

	idx := strings.LastIndex(ref, "/")
	path, name = "/"+strings.Trim(ref[:idx+1], "/"), ref[idx+1:]

	if name == "" || !revisionPattern.MatchString(revision) {
		return "", "", "", fmt.Errorf("%w: expected '[/path/]name[:revision]'", ErrInvalidSecretReference)
	}

	return path, name, revision, nil
}
