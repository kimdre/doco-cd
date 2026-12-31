package docker

import (
	"log/slog"
	"strings"

	"github.com/kimdre/doco-cd/internal/config/deploy"
)

// SelfDeployInputFromLabels rebuilds the deploy context from a deployed stack's
// labels, for the redeploy paths that have no webhook payload. The labels only
// name the source of the deploy config, so deployConfig supplies the repository
// that is deployed if it sets repository_url.
func SelfDeployInputFromLabels(labels map[string]string, deployConfig *deploy.Config) *SelfDeployInput {
	if len(labels) == 0 {
		return nil
	}

	repoKey := ""
	if deployConfig != nil {
		repoKey = normalizeRepositoryForLabelMatch(string(deployConfig.RepositoryUrl))
	}

	return &SelfDeployInput{
		RepoKey:      repoKey,
		RepoName:     strings.TrimSpace(labels[DocoCDLabels.Source.Name]),
		SourceURL:    strings.TrimSpace(labels[DocoCDLabels.Source.URL]),
		SourceType:   strings.TrimSpace(labels[DocoCDLabels.Source.Type]),
		Reference:    strings.TrimSpace(labels[DocoCDLabels.Deployment.TargetRef]),
		ConfigTarget: strings.TrimSpace(labels[DocoCDLabels.Deployment.ConfigTarget]),
		CommitSHA:    strings.TrimSpace(labels[DocoCDLabels.Deployment.CommitSHA]),
		ProjectHash:  strings.TrimSpace(labels[DocoCDLabels.Deployment.ComposeHash]),
		Trigger:      strings.TrimSpace(labels[DocoCDLabels.Deployment.Trigger]),
		Log:          slog.Default(),
	}
}
