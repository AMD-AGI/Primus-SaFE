/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package githubapp

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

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
