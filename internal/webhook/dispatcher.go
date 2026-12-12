package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	randv2 "math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"
)

const (
	pendingPerReceiver    = 16
	maxResponseDrainBytes = 4 << 10
)

type Dispatcher struct {
	done      <-chan struct{}
	receivers []*worker
}

type delivery struct {
	id    string
	event Event
}

type worker struct {
	receiver
	queue        chan delivery
	client       *http.Client
	loadDocument func(context.Context, Event) (Document, error)
	exhausted    uint64
	dropped      atomic.Uint64
}

func New(ctx context.Context, configPath string, loadDocument func(context.Context, Event) (Document, error)) (*Dispatcher, error) {
	if configPath == "" {
		return nil, nil
	}
	receivers, err := readConfig(configPath)
	if err != nil || len(receivers) == 0 {
		return nil, err
	}
	for _, receiver := range receivers {
		if receiver.includeDocument && loadDocument == nil {
			return nil, errors.New("full webhook payloads require a document loader")
		}
	}
	return startDispatcher(ctx, receivers, loadDocument, newHTTPClient()), nil
}

func newHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxResponseHeaderBytes = 64 << 10
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func startDispatcher(ctx context.Context, receivers []receiver, loadDocument func(context.Context, Event) (Document, error), client *http.Client) *Dispatcher {
	dispatcher := &Dispatcher{done: ctx.Done()}
	for _, receiver := range receivers {
		worker := &worker{
			receiver:     receiver,
			queue:        make(chan delivery, pendingPerReceiver),
			client:       client,
			loadDocument: loadDocument,
		}
		dispatcher.receivers = append(dispatcher.receivers, worker)
		go worker.run(ctx)
	}
	return dispatcher
}

func (d *Dispatcher) Enqueue(event Event) {
	if d == nil {
		return
	}
	select {
	case <-d.done:
		return
	default:
	}
	var randomID [16]byte
	_, _ = rand.Read(randomID[:])
	job := delivery{id: base64.RawURLEncoding.EncodeToString(randomID[:]), event: event}
	for _, worker := range d.receivers {
		select {
		case worker.queue <- job:
		default:
			worker.dropped.Add(1)
		}
	}
}

func (w *worker) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-w.queue:
			if ctx.Err() != nil {
				return
			}
			w.deliver(ctx, job)
			if dropped := w.dropped.Swap(0); dropped > 0 {
				slog.Warn("Webhook queue full. Events dropped.", "webhook", w.name, "dropped", dropped)
			}
		}
	}
}

func (w *worker) deliver(ctx context.Context, job delivery) {
	log := slog.With("webhook", w.name, "target_origin", w.url.Scheme+"://"+w.url.Host, "webhook_id", job.id)

	var payload []byte
	delay := w.backoff
	for retry := 0; retry <= w.retries; retry++ {
		var failure string
		if payload == nil {
			payload, failure = w.prepare(ctx, job.event)
		}
		var status int
		if failure == "" {
			status, failure = w.post(ctx, job.id, payload)
		}
		if ctx.Err() != nil {
			return
		}
		attempt := log.With("attempt", retry+1, "status", status)
		if failure == "" {
			attempt.Info("Webhook delivered.")
			return
		}
		attempt.Warn("Webhook delivery attempt failed.", "error", failure)
		if retry < w.retries {
			if !waitForRetry(ctx, delay) {
				return
			}
			delay = min(2*delay, maxBackoffMs*time.Millisecond)
		}
	}

	w.exhausted++
	log.Warn("Webhook retries exhausted.", "exhausted_total", w.exhausted)
}

// waitForRetry jitters each delay between half and the full exponential backoff.
func waitForRetry(ctx context.Context, delay time.Duration) bool {
	half := delay / 2
	timer := time.NewTimer(half + randv2.N(delay-half))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (w *worker) post(ctx context.Context, id string, payload []byte) (int, string) {
	ctx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url.String(), bytes.NewReader(payload))
	if err != nil {
		return 0, "building request failed"
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header = w.headers.Clone()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", timestamp)
	req.Header.Set("webhook-signature", sign(w.secret, id, timestamp, payload))
	res, err := w.client.Do(req)
	if err != nil {
		var networkError net.Error
		if errors.As(err, &networkError) && networkError.Timeout() {
			return 0, "request timed out"
		}
		return 0, "HTTPS request failed"
	}
	// Reading small acknowledgements to EOF allows HTTP/1.1 connection reuse.
	_, _ = io.CopyN(io.Discard, res.Body, maxResponseDrainBytes)
	_ = res.Body.Close()
	if res.StatusCode < http.StatusOK || res.StatusCode >= http.StatusMultipleChoices {
		return res.StatusCode, "receiver returned a non-2xx response"
	}
	return res.StatusCode, ""
}

func sign(secret []byte, id, timestamp string, payload []byte) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(id + "." + timestamp + "."))
	_, _ = mac.Write(payload)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}
