package webhook

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
	"golang.org/x/net/http/httpguts"
)

const (
	defaultTimeoutMs = 5_000
	maxTimeoutMs     = 60_000
	defaultRetries   = 3
	maxRetries       = 10
	defaultBackoffMs = 1_000
	maxBackoffMs     = 60_000
)

type fileConfig struct {
	Webhooks []receiverConfig `yaml:"webhooks"`
}

type receiverConfig struct {
	Name            string            `yaml:"name"`
	URL             string            `yaml:"url"`
	Enabled         *bool             `yaml:"enabled"`
	IncludeDocument bool              `yaml:"includeDocument"`
	SecretRef       string            `yaml:"secretRef"`
	CustomHeaders   map[string]string `yaml:"customHeaders"`
	TimeoutMs       *int              `yaml:"timeoutMs"`
	RetryPolicy     retryConfig       `yaml:"retryPolicy"`
}

type retryConfig struct {
	MaxRetries *int `yaml:"maxRetries"`
	BackoffMs  *int `yaml:"backoffMs"`
}

type receiver struct {
	name            string
	url             *url.URL
	headers         http.Header
	secret          []byte
	includeDocument bool
	timeout         time.Duration
	retries         int
	backoff         time.Duration
}

func readConfig(path string) ([]receiver, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("opening CBOM webhook configuration failed")
	}
	defer func() { _ = file.Close() }()

	decoder := yaml.NewDecoder(file)
	decoder.KnownFields(true)
	var cfg fileConfig
	if err := decoder.Decode(&cfg); err != nil {
		return nil, errors.New("invalid CBOM webhook configuration YAML")
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("CBOM webhook configuration must contain one YAML document")
	}

	var receivers []receiver
	names := make(map[string]bool)
	secrets := make(map[string]bool)
	for index, raw := range cfg.Webhooks {
		if raw.Enabled != nil && !*raw.Enabled {
			continue
		}
		configured, err := validateReceiver(raw)
		if err != nil {
			return nil, fmt.Errorf("webhooks[%d]: %w", index, err)
		}
		if names[configured.name] {
			return nil, fmt.Errorf("webhooks[%d]: name must be unique", index)
		}
		secret := string(configured.secret)
		if secrets[secret] {
			return nil, fmt.Errorf("webhooks[%d]: signing secret must be unique per receiver", index)
		}
		names[configured.name] = true
		secrets[secret] = true
		receivers = append(receivers, configured)
	}
	return receivers, nil
}

func validateReceiver(cfg receiverConfig) (receiver, error) {
	if strings.TrimSpace(cfg.Name) == "" || len(cfg.Name) > 128 {
		return receiver{}, errors.New("name must be nonempty and at most 128 bytes")
	}
	target, err := url.Parse(cfg.URL)
	if err != nil || target.Scheme != "https" || target.Hostname() == "" || target.User != nil || target.Fragment != "" {
		return receiver{}, errors.New("url must be an absolute HTTPS URL without user info or a fragment")
	}

	timeout := valueOrDefault(cfg.TimeoutMs, defaultTimeoutMs)
	if timeout < 1 || timeout > maxTimeoutMs {
		return receiver{}, fmt.Errorf("timeoutMs must be between 1 and %d", maxTimeoutMs)
	}
	retries := valueOrDefault(cfg.RetryPolicy.MaxRetries, defaultRetries)
	if retries < 0 || retries > maxRetries {
		return receiver{}, fmt.Errorf("retryPolicy.maxRetries must be between 0 and %d", maxRetries)
	}
	backoff := valueOrDefault(cfg.RetryPolicy.BackoffMs, defaultBackoffMs)
	if backoff < 1 || backoff > maxBackoffMs {
		return receiver{}, fmt.Errorf("retryPolicy.backoffMs must be between 1 and %d", maxBackoffMs)
	}

	headers, err := validateHeaders(cfg.CustomHeaders)
	if err != nil {
		return receiver{}, err
	}
	secret, err := readSecret(cfg.SecretRef)
	if err != nil {
		return receiver{}, err
	}
	return receiver{
		name:            cfg.Name,
		url:             target,
		headers:         headers,
		secret:          secret,
		includeDocument: cfg.IncludeDocument,
		timeout:         time.Duration(timeout) * time.Millisecond,
		retries:         retries,
		backoff:         time.Duration(backoff) * time.Millisecond,
	}, nil
}

func valueOrDefault(value *int, fallback int) int {
	if value == nil {
		return fallback
	}
	return *value
}

func validateHeaders(configured map[string]string) (http.Header, error) {
	headers := make(http.Header, len(configured))
	for name, value := range configured {
		if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(value) {
			return nil, errors.New("customHeaders contains an invalid header")
		}
		canonical := http.CanonicalHeaderKey(name)
		switch canonical {
		case "Content-Type", "Content-Encoding", "Content-Length", "Host", "Connection", "Keep-Alive",
			"Proxy-Authorization", "Proxy-Connection", "Transfer-Encoding", "Trailer", "Te", "Upgrade", "Expect",
			"Webhook-Id", "Webhook-Timestamp", "Webhook-Signature":
			return nil, errors.New("customHeaders contains a reserved header")
		}
		if _, exists := headers[canonical]; exists {
			return nil, errors.New("customHeaders contains duplicate header names")
		}
		headers.Set(canonical, value)
	}
	return headers, nil
}

func readSecret(path string) ([]byte, error) {
	if path == "" {
		return nil, errors.New("secretRef must name a mounted signing secret file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("reading the signing secret file failed")
	}
	encoded, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "whsec_")
	if !ok {
		return nil, errors.New("signing secret must start with whsec_")
	}
	secret, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(secret) < 24 || len(secret) > 64 || base64.StdEncoding.EncodeToString(secret) != encoded {
		return nil, errors.New("signing secret must contain 24 to 64 base64-encoded bytes")
	}
	return secret, nil
}
