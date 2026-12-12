package service

import (
	"context"

	"github.com/OmniTrustILM/cbom-repository/internal/store"
	"github.com/OmniTrustILM/cbom-repository/internal/webhook"
)

// EnableWebhooks configures upload notifications before the service starts accepting requests.
func (s *Service) EnableWebhooks(ctx context.Context, path string) error {
	dispatcher, err := webhook.New(ctx, path, s.loadWebhookDocument)
	if err != nil {
		return err
	}
	if dispatcher != nil {
		s.notifyUpload = dispatcher.Enqueue
	}
	return nil
}

func (s Service) loadWebhookDocument(ctx context.Context, event webhook.Event) (webhook.Document, error) {
	receipt := store.UploadReceipt{ETag: event.ExpectedETag, VersionID: event.ExpectedVersionID}
	object, err := s.store.GetUploadedObject(ctx, event.S3Key, receipt, event.MaxDocumentBytes)
	if err != nil {
		return webhook.Document{}, err
	}
	return webhook.Document{
		Body:        object.Body,
		Size:        int64(len(object.Body)),
		ETag:        object.ETag,
		ContentType: object.ContentType,
		UploadedAt:  object.LastModified,
	}, nil
}
