/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package githubapp

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// APIBaseURL is the public GitHub REST API endpoint.
const APIBaseURL = "https://api.github.com"

// Credentials identifies a GitHub App installation and its signing key.
type Credentials struct {
	AppID          string
	InstallationID string
	PrivateKey     string
}

// Validate checks the credential without calling GitHub.
func (c Credentials) Validate() error {
	installationID := strings.TrimSpace(c.InstallationID)
	if strings.TrimSpace(c.AppID) == "" || installationID == "" || strings.TrimSpace(c.PrivateKey) == "" {
		return fmt.Errorf("github app credential is incomplete")
	}
	for _, digit := range installationID {
		if digit < '0' || digit > '9' {
			return fmt.Errorf("github app installation ID must contain only digits")
		}
	}
	_, err := parseRSAPrivateKey(c.PrivateKey)
	return err
}

// InstallationToken exchanges a signed GitHub App JWT for an installation token.
func (c Credentials) InstallationToken(ctx context.Context, client *http.Client, baseURL string, now time.Time) (string, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}
	c.InstallationID = strings.TrimSpace(c.InstallationID)

	jwt, err := c.createAppJWT(now)
	if err != nil {
		return "", err
	}

	url := strings.TrimRight(baseURL, "/") + "/app/installations/" + c.InstallationID + "/access_tokens"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return "", fmt.Errorf("create github app installation token request")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Authorization", "Bearer "+jwt)

	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("github app installation token request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("github app installation token: status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", fmt.Errorf("read github app installation token response")
	}
	var result struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("invalid github app installation token response")
	}
	if strings.TrimSpace(result.Token) == "" {
		return "", fmt.Errorf("github app installation token response has no token")
	}
	return strings.TrimSpace(result.Token), nil
}

// createAppJWT signs a short-lived JWT for the GitHub App.
func (c Credentials) createAppJWT(now time.Time) (string, error) {
	key, err := parseRSAPrivateKey(c.PrivateKey)
	if err != nil {
		return "", err
	}

	claims := map[string]interface{}{
		"iat": now.Add(-time.Minute).Unix(),
		"exp": now.Add(10 * time.Minute).Unix(),
		"iss": strings.TrimSpace(c.AppID),
	}
	header := map[string]string{
		"alg": "RS256",
		"typ": "JWT",
	}

	headerJSON, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}

	encodedHeader := base64.RawURLEncoding.EncodeToString(headerJSON)
	encodedClaims := base64.RawURLEncoding.EncodeToString(claimsJSON)
	signingInput := encodedHeader + "." + encodedClaims

	hashed := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hashed[:])
	if err != nil {
		return "", fmt.Errorf("sign github app jwt: %w", err)
	}

	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// parseRSAPrivateKey decodes a PKCS#1 or PKCS#8 PEM key with literal or escaped newlines.
func parseRSAPrivateKey(raw string) (*rsa.PrivateKey, error) {
	pemText := strings.TrimSpace(raw)
	if !strings.Contains(pemText, "\n") {
		pemText = strings.ReplaceAll(pemText, `\n`, "\n")
	}

	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, fmt.Errorf("decode github app private key PEM")
	}

	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}

	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse github app private key")
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("github app private key is not RSA")
	}
	return key, nil
}
