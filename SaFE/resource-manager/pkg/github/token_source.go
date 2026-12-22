/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package github

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/githubapp"
)

type gitHubTokenProvider interface {
	Token(ctx context.Context, credential *GitHubCredential) (string, error)
}

type GitHubTokenSource struct {
	baseURL    string
	httpClient *http.Client
	now        func() time.Time
}

// NewGitHubTokenSource creates a token source for the public GitHub API.
func NewGitHubTokenSource() *GitHubTokenSource {
	return &GitHubTokenSource{
		baseURL:    githubapp.APIBaseURL,
		httpClient: &http.Client{Timeout: 30 * time.Second},
		now:        time.Now,
	}
}

// Token returns a PAT or requests a GitHub App installation token.
func (s *GitHubTokenSource) Token(ctx context.Context, credential *GitHubCredential) (string, error) {
	if credential == nil {
		return "", fmt.Errorf("github credential is nil")
	}

	switch credential.Type {
	case gitHubAuthTypePAT:
		if strings.TrimSpace(credential.Token) == "" {
			return "", fmt.Errorf("github PAT credential is empty")
		}
		return strings.TrimSpace(credential.Token), nil
	case gitHubAuthTypeApp:
		app := githubapp.Credentials{
			AppID:          credential.AppID,
			InstallationID: credential.InstallationID,
			PrivateKey:     credential.PrivateKey,
		}
		return app.InstallationToken(ctx, s.httpClient, s.baseURL, s.now())
	default:
		return "", fmt.Errorf("unsupported github credential type %q", credential.Type)
	}
}
