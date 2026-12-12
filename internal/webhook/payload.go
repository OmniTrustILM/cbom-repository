package webhook

import (
	"context"
	"encoding/json"
	"time"
)

type Event struct {
	SerialNumber      string
	Version           int
	CreatedAt         time.Time
	CryptoStats       json.RawMessage
	S3Key             string
	ExpectedETag      string
	ExpectedVersionID string
	MaxDocumentBytes  int64
}

type Document struct {
	Body        []byte
	Size        int64
	ETag        string
	ContentType string
	UploadedAt  time.Time
}

type documentMetadata struct {
	S3Key       string    `json:"s3Key"`
	Size        int64     `json:"size"`
	ETag        string    `json:"etag"`
	ContentType string    `json:"contentType"`
	UploadedAt  time.Time `json:"uploadedAt"`
}

func (w *worker) prepare(ctx context.Context, event Event) ([]byte, string) {
	payload, err := encodeEvent(event)
	if err != nil {
		return nil, "encoding event failed"
	}
	if !w.includeDocument {
		return payload, ""
	}
	ctx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	document, err := w.loadDocument(ctx, event)
	if err != nil {
		return nil, "loading stored CBOM failed"
	}
	if !json.Valid(document.Body) {
		return nil, "stored CBOM is invalid JSON"
	}
	metadata, err := json.Marshal(documentMetadata{
		S3Key:       event.S3Key,
		Size:        document.Size,
		ETag:        document.ETag,
		ContentType: document.ContentType,
		UploadedAt:  document.UploadedAt.UTC(),
	})
	if err != nil {
		return nil, "encoding S3 metadata failed"
	}

	// Embed the stored bytes directly because JSON marshaling compacts raw values.
	payload = append(payload[:len(payload)-1], `,"metadata":`...)
	payload = append(payload, metadata...)
	payload = append(payload, `,"cbom":`...)
	payload = append(payload, document.Body...)
	return append(payload, '}'), ""
}

func encodeEvent(event Event) ([]byte, error) {
	return json.Marshal(struct {
		Type         string          `json:"event"`
		SerialNumber string          `json:"serialNumber"`
		Version      int             `json:"version"`
		CreatedAt    time.Time       `json:"created_at"`
		CryptoStats  json.RawMessage `json:"cryptoStats"`
	}{"cbom.uploaded", event.SerialNumber, event.Version, event.CreatedAt.UTC(), event.CryptoStats})
}
