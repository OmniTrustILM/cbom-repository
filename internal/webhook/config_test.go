package webhook

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLoadConfiguration(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	d, err := New(ctx, "", nil)
	require.NoError(t, err)
	require.Nil(t, d)
	d.Enqueue(Event{})

	path := filepath.Join(t.TempDir(), "webhooks.yaml")
	writeConfigFile(t, path, "webhooks:\n  - enabled: false\n")
	d, err = New(ctx, path, nil)
	require.NoError(t, err)
	require.Nil(t, d)

	secretOne, secretTwo := signingSecrets(t)
	config := fmt.Sprintf(`webhooks:
  - enabled: false
    name: ignored
  - name: first
    url: https://receiver.example/hook
    secretRef: %s
    customHeaders:
      x-example: configured
  - name: second
    url: https://another.example/hook?q=secret
    secretRef: %s
    includeDocument: true
    enabled: true
    timeoutMs: 120
    retryPolicy:
      maxRetries: 0
      backoffMs: 20
`, secretOne, secretTwo)
	writeConfigFile(t, path, config)

	receivers, err := readConfig(path)
	require.NoError(t, err)
	require.Len(t, receivers, 2)
	require.Equal(t, "configured", receivers[0].headers.Get("X-Example"))
	require.Equal(t, 5*time.Second, receivers[0].timeout)
	require.Equal(t, 3, receivers[0].retries)
	require.Equal(t, time.Second, receivers[0].backoff)
	require.False(t, receivers[0].includeDocument)
	require.True(t, receivers[1].includeDocument)
	require.Equal(t, 120*time.Millisecond, receivers[1].timeout)
	require.Zero(t, receivers[1].retries)
	require.Equal(t, 20*time.Millisecond, receivers[1].backoff)

	d, err = New(ctx, path, nil)
	require.ErrorContains(t, err, "document loader")
	require.Nil(t, d)
	d, err = New(ctx, path, func(context.Context, Event) (Document, error) { return Document{}, nil })
	require.NoError(t, err)
	require.NotNil(t, d)
	cancel()
	d.Enqueue(Event{})
}

func TestRejectInvalidConfiguration(t *testing.T) {
	secretOne, secretTwo := signingSecrets(t)
	valid := fmt.Sprintf("  - name: first\n    url: https://receiver.example/hook\n    secretRef: %s\n", secretOne)
	another := fmt.Sprintf("  - name: second\n    url: https://receiver.example/hook\n    secretRef: %s\n", secretTwo)
	marker := "must-never-appear-in-error"
	for _, tt := range []struct {
		name      string
		receivers string
		wantError string
	}{
		{"empty name", strings.Replace(valid, "name: first", "name: ''", 1), "name must be nonempty"},
		{"plain HTTP", strings.Replace(valid, "https:", "http:", 1), "absolute HTTPS"},
		{"URL credentials", strings.Replace(valid, "https://", "https://"+marker+"@", 1), "absolute HTTPS"},
		{"fragment", strings.Replace(valid, "/hook", "/hook#"+marker, 1), "absolute HTTPS"},
		{"missing service secret", strings.Replace(valid, "secretRef: "+secretOne, "secretRef: ''", 1), "mounted signing secret"},
		{"missing secret file", strings.Replace(valid, secretOne, secretOne+"-absent", 1), "reading the signing secret"},
		{"duplicate name", valid + strings.Replace(another, "name: second", "name: first", 1), "name must be unique"},
		{"duplicate secret", valid + strings.Replace(another, secretTwo, secretOne, 1), "secret must be unique"},
		{"inline secret field", valid + "    secret: " + marker + "\n", "invalid CBOM webhook configuration YAML"},
		{"malformed configuration", valid + "    timeoutMs: " + marker + "\n", "invalid CBOM webhook configuration YAML"},
		{"multiple documents", valid + "---\nwebhooks: []\n", "one YAML document"},
		{"invalid timeout", valid + "    timeoutMs: 0\n", "timeoutMs must be between"},
		{"invalid retries", valid + "    retryPolicy: {maxRetries: 11}\n", "maxRetries must be between"},
		{"invalid backoff", valid + "    retryPolicy: {backoffMs: -1}\n", "backoffMs must be between"},
		{"mandatory header", valid + "    customHeaders: {WebHook-Signature: evil}\n", "reserved header"},
		{"routing header", valid + "    customHeaders: {Host: evil}\n", "reserved header"},
		{"invalid header name", valid + "    customHeaders: {'invalid name': evil}\n", "invalid header"},
		{"invalid header value", valid + "    customHeaders: {X-Example: \"x\\ry\"}\n", "invalid header"},
		{"duplicate header", valid + "    customHeaders: {X-example: x, X-Example: y}\n", "duplicate header"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "webhooks.yaml")
			writeConfigFile(t, path, "webhooks:\n"+tt.receivers)
			_, err := readConfig(path)
			require.ErrorContains(t, err, tt.wantError)
			require.NotContains(t, err.Error(), marker)
		})
	}
	_, err := readConfig(filepath.Join(t.TempDir(), "absent.yaml"))
	require.ErrorContains(t, err, "opening CBOM webhook")
}

func TestValidateSigningSecret(t *testing.T) {
	for _, tt := range []struct {
		name string
		text string
		ok   bool
	}{
		{"missing prefix", base64.StdEncoding.EncodeToString(make([]byte, 24)), false},
		{"invalid base64", "whsec_bad!", false},
		{"too short", encodeSecret(make([]byte, 23)), false},
		{"too long", encodeSecret(make([]byte, 65)), false},
		{"minimum with trailing newline", encodeSecret(make([]byte, 24)) + "\n", true},
		{"maximum", encodeSecret(make([]byte, 64)), true},
		{"embedded line break", "whsec_AAAA\nAAAAAAAAAAAAAAAAAAAAAAAAAAAA", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "secret")
			writeConfigFile(t, path, tt.text)
			secret, err := readSecret(path)
			if tt.ok {
				require.NoError(t, err)
				require.GreaterOrEqual(t, len(secret), 24)
				return
			}
			require.Error(t, err)
		})
	}
}

func signingSecrets(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
	writeConfigFile(t, first, encodeSecret(bytes.Repeat([]byte{1}, 24)))
	writeConfigFile(t, second, encodeSecret(bytes.Repeat([]byte{2}, 24)))
	return first, second
}

func encodeSecret(secret []byte) string {
	return "whsec_" + base64.StdEncoding.EncodeToString(secret)
}

func writeConfigFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}
