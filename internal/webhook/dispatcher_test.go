package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type receivedAttempt struct {
	method  string
	headers http.Header
	body    []byte
	err     error
}

func TestFullWebhookRetryAndSignature(t *testing.T) {
	attempts := make(chan receivedAttempt, 2)
	var failures atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		attempts <- receivedAttempt{r.Method, r.Header, body, err}
		if failures.Add(1) == 1 {
			// Cross the wire timestamp's one-second boundary before requesting a retry.
			stamp, _ := strconv.ParseInt(r.Header.Get("webhook-timestamp"), 10, 64)
			time.Sleep(time.Until(time.Unix(stamp+1, 0)))
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	event := exampleEvent()
	stored := []byte("{ \n  \"name\" : \"<stored>\"\n}\n")
	var loads atomic.Int32
	endpoint := exampleReceiver(t, server.URL)
	endpoint.includeDocument = true
	endpoint.retries = 1
	dispatcher := startDispatcher(ctx, []receiver{endpoint}, func(ctx context.Context, requested Event) (Document, error) {
		loads.Add(1)
		if requested.S3Key != event.S3Key {
			return Document{}, errors.New("unexpected object key")
		}
		return Document{
			Body: stored, Size: int64(len(stored)), ETag: `"s3-etag"`, ContentType: "application/json",
			UploadedAt: event.CreatedAt.Add(-time.Second),
		}, nil
	}, trustTLSServer(server))
	dispatcher.Enqueue(event)

	first, second := await(t, attempts), await(t, attempts)
	require.EqualValues(t, 1, loads.Load())
	require.Equal(t, http.MethodPost, first.method)
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	require.Equal(t, "application/json", first.headers.Get("Content-Type"))
	require.Equal(t, "webhook-client", first.headers.Get("X-Client-Id"))
	require.Equal(t, "webhook-client", second.headers.Get("X-Client-Id"))
	require.Equal(t, first.body, second.body)
	require.Contains(t, string(first.body), `"cbom":`+string(stored))
	require.JSONEq(t, `{
	  "event": "cbom.uploaded",
	  "serialNumber": "urn:uuid:853e3224-68a7-414f-9060-f28ffa627aad",
	  "version": 3,
	  "created_at": "2026-12-12T12:00:00Z",
	  "cryptoStats": {"algorithms": 3},
	  "metadata": {
	    "s3Key": "urn:uuid:853e3224-68a7-414f-9060-f28ffa627aad-3",
	    "size": `+strconv.Itoa(len(stored))+`,
	    "etag": "\"s3-etag\"",
	    "contentType": "application/json",
	    "uploadedAt": "2026-12-12T11:59:59Z"
	  },
	  "cbom": {"name": "<stored>"}
	}`, string(first.body))

	id := first.headers.Get("webhook-id")
	entropy, err := base64.RawURLEncoding.DecodeString(id)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(entropy), 16)
	require.Equal(t, id, second.headers.Get("webhook-id"))
	require.NotEqual(t, first.headers.Get("webhook-timestamp"), second.headers.Get("webhook-timestamp"))
	require.NotEqual(t, first.headers.Get("webhook-signature"), second.headers.Get("webhook-signature"))
	for _, attempt := range []receivedAttempt{first, second} {
		key := hmac.New(sha256.New, endpoint.secret)
		signed := []byte(id + "." + attempt.headers.Get("webhook-timestamp") + "." + string(attempt.body))
		_, err := key.Write(signed)
		require.NoError(t, err)
		require.Equal(t, "v1,"+base64.StdEncoding.EncodeToString(key.Sum(nil)), attempt.headers.Get("webhook-signature"))
	}
}

func TestWebhookReceiversAreIndependentAndBounded(t *testing.T) {
	started := make(chan struct{}, 1)
	fast := make(chan receivedAttempt, 1)
	unblock := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			started <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
			return
		}
		body, err := io.ReadAll(r.Body)
		fast <- receivedAttempt{r.Method, r.Header, body, err}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	defer close(unblock)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	slowReceiver, fastReceiver := exampleReceiver(t, server.URL+"/slow"), exampleReceiver(t, server.URL+"/fast")
	slowReceiver.timeout = 20 * time.Second
	d := startDispatcher(ctx, []receiver{slowReceiver, fastReceiver}, nil, trustTLSServer(server))
	event := exampleEvent()
	d.Enqueue(event)
	await(t, started)
	first := await(t, fast)

	for range pendingPerReceiver + 1 {
		d.Enqueue(event)
		latest := await(t, fast)
		require.NotEqual(t, first.headers.Get("webhook-id"), latest.headers.Get("webhook-id"))
	}
	require.Equal(t, pendingPerReceiver, len(d.receivers[0].queue))
	require.EqualValues(t, 1, d.receivers[0].dropped.Load())
	require.JSONEq(t, `{"event":"cbom.uploaded","serialNumber":"urn:uuid:853e3224-68a7-414f-9060-f28ffa627aad","version":3,"created_at":"2026-12-12T12:00:00Z","cryptoStats":{"algorithms":3}}`, string(first.body))
}

func TestWebhookEnqueueRespectsDispatcherCancellation(t *testing.T) {
	queue := make(chan delivery, 1)
	receivers := []*worker{{queue: queue}}

	running := startDispatcher(context.Background(), nil, nil, nil)
	running.receivers = receivers
	event := exampleEvent()
	running.Enqueue(event)
	require.Len(t, queue, 1)
	require.Equal(t, event, (<-queue).event)

	ctx, cancel := context.WithCancel(t.Context())
	stopped := startDispatcher(ctx, nil, nil, nil)
	stopped.receivers = receivers
	cancel()
	stopped.Enqueue(event)
	require.Empty(t, queue)
}

func TestWebhookTLSAndRedirectPolicy(t *testing.T) {
	var redirected atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/untrusted" {
			redirected.Store(true)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Redirect(w, r, "/untrusted", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	receiver := exampleReceiver(t, server.URL+"/origin")

	trusted := worker{receiver: receiver, client: trustTLSServer(server)}
	trusted.deliver(t.Context(), delivery{id: "signed", event: exampleEvent()})
	require.EqualValues(t, 1, trusted.exhausted)
	require.False(t, redirected.Load())

	untrusted := worker{receiver: receiver, client: newHTTPClient()}
	status, failure := untrusted.post(t.Context(), "signed", []byte(`{}`))
	require.Zero(t, status)
	require.Equal(t, "HTTPS request failed", failure)
}

func TestWebhookDeadlineAndCanceledRetry(t *testing.T) {
	worker := worker{
		receiver: exampleReceiver(t, "https://receiver.example"),
		client: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})},
	}
	worker.timeout = time.Millisecond
	status, failure := worker.post(t.Context(), "signed", []byte(`{}`))
	require.Zero(t, status)
	require.Equal(t, "request timed out", failure)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.False(t, waitForRetry(ctx, time.Hour))
}

func TestWebhookReusesHTTP1ConnectionAfterAcknowledgement(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Proto != "HTTP/1.1" {
			w.WriteHeader(http.StatusHTTPVersionNotSupported)
			return
		}
		_, _ = io.WriteString(w, "acknowledged")
	}))
	defer server.Close()

	connections := make(chan httptrace.GotConnInfo, 2)
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { connections <- info },
	})
	w := worker{receiver: exampleReceiver(t, server.URL), client: trustTLSServer(server)}
	for _, id := range []string{"first", "second"} {
		status, failure := w.post(ctx, id, []byte(`{}`))
		require.Equal(t, http.StatusOK, status)
		require.Empty(t, failure)
	}

	first, second := await(t, connections), await(t, connections)
	require.False(t, first.Reused)
	require.True(t, second.Reused)
	require.Same(t, first.Conn, second.Conn)
}

func TestWebhookBoundsDrainForUnknownLengthAcknowledgement(t *testing.T) {
	body := &countedAcknowledgement{Reader: bytes.NewReader(make([]byte, maxResponseDrainBytes+1))}
	w := worker{
		receiver: exampleReceiver(t, "https://receiver.example"),
		client: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: body, ContentLength: -1}, nil
		})},
	}

	status, failure := w.post(t.Context(), "signed", []byte(`{}`))
	require.Equal(t, http.StatusServiceUnavailable, status)
	require.Equal(t, "receiver returned a non-2xx response", failure)
	require.Equal(t, 1, body.Len())
	require.True(t, body.closed)
}

func TestWebhookPayloadFailures(t *testing.T) {
	event := exampleEvent()
	w := worker{}
	invalidEvent := event
	invalidEvent.CryptoStats = json.RawMessage("bad")
	_, failure := w.prepare(t.Context(), invalidEvent)
	require.Equal(t, "encoding event failed", failure)

	w.includeDocument = true
	w.loadDocument = func(context.Context, Event) (Document, error) {
		return Document{}, errors.New("a backend error may carry secrets")
	}
	_, failure = w.prepare(t.Context(), event)
	require.Equal(t, "loading stored CBOM failed", failure)

	w.loadDocument = func(context.Context, Event) (Document, error) {
		return Document{Body: []byte("damaged")}, nil
	}
	_, failure = w.prepare(t.Context(), event)
	require.Equal(t, "stored CBOM is invalid JSON", failure)

	w.loadDocument = func(context.Context, Event) (Document, error) {
		return Document{Body: []byte(`{}`), UploadedAt: time.Date(10_000, 1, 1, 0, 0, 0, 0, time.UTC)}, nil
	}
	_, failure = w.prepare(t.Context(), event)
	require.Equal(t, "encoding S3 metadata failed", failure)
}

func await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for webhook")
		var zero T
		return zero
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type countedAcknowledgement struct {
	*bytes.Reader
	closed bool
}

func (body *countedAcknowledgement) Close() error {
	body.closed = true
	return nil
}

func trustTLSServer(server *httptest.Server) *http.Client {
	client := newHTTPClient()
	client.Transport.(*http.Transport).TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig
	return client
}

func exampleReceiver(t *testing.T, target string) receiver {
	t.Helper()
	parsed, err := url.Parse(target)
	require.NoError(t, err)
	return receiver{
		name: "test-webhook", url: parsed, headers: http.Header{"X-Client-Id": {"webhook-client"}},
		secret: bytes.Repeat([]byte{3}, 24), timeout: 2 * time.Second, backoff: time.Millisecond,
	}
}

func exampleEvent() Event {
	const urn = "urn:uuid:853e3224-68a7-414f-9060-f28ffa627aad"
	return Event{
		SerialNumber: urn,
		Version:      3,
		CreatedAt:    time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC),
		CryptoStats:  json.RawMessage(`{"algorithms":3}`),
		S3Key:        urn + "-3",
	}
}
