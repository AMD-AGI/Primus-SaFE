/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package githubapp

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type tokenTransport struct{ t *testing.T }

// RoundTrip checks the installation path and returns a local token response.
func (tr tokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	assert.Equal(tr.t, "/app/installations/123/access_tokens", req.URL.Path)
	return &http.Response{
		StatusCode: http.StatusCreated,
		Body:       io.NopCloser(strings.NewReader(`{"token":"test-token"}`)),
	}, nil
}

// TestInstallationTokenTrimsInstallationID checks surrounding whitespace and digit validation.
func TestInstallationTokenTrimsInstallationID(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	creds := Credentials{
		AppID:          "42",
		InstallationID: " 123\n",
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{
			Type:  "RSA PRIVATE KEY",
			Bytes: x509.MarshalPKCS1PrivateKey(key),
		})),
	}
	client := &http.Client{Transport: tokenTransport{t}}
	token, err := creds.InstallationToken(context.Background(), client, "https://example.invalid", time.Now())
	assert.NoError(t, err)
	assert.Equal(t, "test-token", token)

	creds.InstallationID = "12 3\n"
	_, err = creds.InstallationToken(context.Background(), client, "https://example.invalid", time.Now())
	assert.EqualError(t, err, "github app installation ID must contain only digits")

	creds.InstallationID = " \n"
	_, err = creds.InstallationToken(context.Background(), client, "https://example.invalid", time.Now())
	assert.EqualError(t, err, "github app credential is incomplete")
}

// TestInstallationTokenNamesTheFailedRequest checks that a request without an answer returns its cause and no credential.
func TestInstallationTokenNamesTheFailedRequest(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	creds := Credentials{
		AppID:          "42",
		InstallationID: "123",
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{
			Type:  "RSA PRIVATE KEY",
			Bytes: x509.MarshalPKCS1PrivateKey(key),
		})),
	}
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()

	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool()}}}
	_, err = creds.InstallationToken(context.Background(), client, server.URL, time.Now())
	require.Error(t, err)
	assert.ErrorContains(t, err, "github app installation token request failed: ")
	var unknown x509.UnknownAuthorityError
	assert.ErrorAs(t, err, &unknown)
	assert.NotContains(t, err.Error(), "Bearer")
}

// TestParseRSAPrivateKeyPKCS1 checks PKCS#1 PEM decoding.
func TestParseRSAPrivateKeyPKCS1(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	assert.NoError(t, err)
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	got, err := parseRSAPrivateKey(string(pemBytes))
	assert.NoError(t, err)
	assert.NotNil(t, got)
}

// TestParseRSAPrivateKeyPKCS8WithEscapedNewlines checks single-line PKCS#8 PEM decoding.
func TestParseRSAPrivateKeyPKCS8WithEscapedNewlines(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	assert.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	assert.NoError(t, err)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	escaped := strings.ReplaceAll(string(pemBytes), "\n", `\n`)
	got, err := parseRSAPrivateKey(escaped)
	assert.NoError(t, err)
	assert.NotNil(t, got)
}

// TestParseRSAPrivateKeyInvalid checks that malformed PEM is rejected.
func TestParseRSAPrivateKeyInvalid(t *testing.T) {
	_, err := parseRSAPrivateKey("not-a-pem")
	assert.Error(t, err)
}
