package service

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OmniTrustILM/cbom-repository/internal/store"
	mockS3 "github.com/OmniTrustILM/cbom-repository/internal/store/mock"
	"github.com/OmniTrustILM/cbom-repository/internal/webhook"
	"github.com/aws/aws-sdk-go-v2/aws"
	manager "github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestUploadEnqueuesOnlySuccessfulNumberedBOM(t *testing.T) {
	const serial = "urn:uuid:550e8400-e29b-11d4-a716-446655440000"
	putErr := errors.New("S3 write failed")
	service, err := New(store.Store{}, Config{})
	require.NoError(t, err)

	for _, test := range []struct {
		name      string
		body      string
		writes    []string
		uploadErr error
		wantErr   error
	}{
		{name: "numbered", body: minimalBOMJSON(t, true, serial, 3, false), writes: []string{"-3"}},
		{name: "generated serial and version", body: minimalBOMJSON(t, false, "", 0, false), writes: []string{"-original", "-1"}},
		{name: "assigned next version", body: minimalBOMJSON(t, true, serial, 0, false), writes: []string{"-3"}},
		{name: "conflict", body: minimalBOMJSON(t, true, serial, 3, false), wantErr: ErrAlreadyExists},
		{name: "invalid", body: "invalid", wantErr: ErrValidation},
		{name: "write failed", body: minimalBOMJSON(t, true, serial, 3, false), writes: []string{"-3"}, uploadErr: putErr, wantErr: putErr},
		{name: "canonical write failed", body: minimalBOMJSON(t, false, "", 0, false), writes: []string{"-original", "-1"}, uploadErr: putErr, wantErr: putErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			client := mockS3.NewMockS3Contract(ctrl)
			managerMock := mockS3.NewMockS3Manager(ctrl)
			svc := service.WithStore(store.New(store.Config{Bucket: "bucket"}, client, managerMock))
			var events []webhook.Event
			svc.notifyUpload = func(event webhook.Event) { events = append(events, event) }

			switch {
			case errors.Is(test.wantErr, ErrAlreadyExists):
				client.EXPECT().HeadObject(gomock.Any(), gomock.Any()).Return(&s3.HeadObjectOutput{}, nil)
			case test.name == "assigned next version":
				client.EXPECT().ListObjectsV2(gomock.Any(), gomock.Any(), gomock.Any()).Return(&s3.ListObjectsV2Output{
					Contents: []types.Object{{Key: aws.String(serial + "-2")}},
				}, nil)
			case len(test.writes) > 0:
				client.EXPECT().HeadObject(gomock.Any(), gomock.Any()).Return(nil, &types.NotFound{})
			}

			var numberedKey, numberedBody, numberedStats string
			var writes []any
			for i, suffix := range test.writes {
				writes = append(writes, managerMock.EXPECT().UploadObject(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, input *manager.UploadObjectInput, _ ...func(*manager.Options)) (*manager.UploadObjectOutput, error) {
						require.Empty(t, events)
						require.True(t, strings.HasSuffix(*input.Key, suffix))
						if i < len(test.writes)-1 {
							return nil, nil
						}
						body, err := io.ReadAll(input.Body)
						require.NoError(t, err)
						numberedKey, numberedBody, numberedStats = *input.Key, string(body), input.Metadata[store.MetaCryptoStatsKey]
						return &manager.UploadObjectOutput{ETag: aws.String(`"etag"`), VersionID: aws.String("object-version")}, test.uploadErr
					}))
			}
			gomock.InOrder(writes...)

			started := time.Now()
			result, err := svc.UploadBOM(t.Context(), io.NopCloser(strings.NewReader(test.body)), "1.6")
			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				require.Empty(t, events)
				return
			}
			require.NoError(t, err)
			require.Len(t, events, 1)
			event := events[0]
			require.Equal(t, result.SerialNumber, event.SerialNumber)
			require.Equal(t, result.Version, event.Version)
			require.Equal(t, numberedKey, event.S3Key)
			require.Equal(t, int64(len(numberedBody)), event.MaxDocumentBytes)
			require.Equal(t, numberedStats, string(event.CryptoStats))
			require.Equal(t, `"etag"`, event.ExpectedETag)
			require.Equal(t, "object-version", event.ExpectedVersionID)
			require.WithinRange(t, event.CreatedAt, started, time.Now())
			require.Contains(t, numberedBody, event.SerialNumber)
		})
	}
}

func TestConfigureUploadWebhooks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "webhooks.yaml")
	signingKey := base64.StdEncoding.EncodeToString(make([]byte, 24))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "secret"), []byte("whsec_"+signingKey), 0o600))
	require.NoError(t, os.WriteFile(path, []byte("webhooks:\n  - name: test\n    url: https://example.test/receiver\n    secretRef: "+filepath.Join(dir, "secret")+"\n"), 0o600))

	svc := Service{}
	require.NoError(t, svc.EnableWebhooks(t.Context(), ""))
	require.Nil(t, svc.notifyUpload)
	require.Error(t, svc.EnableWebhooks(t.Context(), filepath.Join(dir, "missing.yaml")))
	require.NoError(t, svc.EnableWebhooks(t.Context(), path))
	require.NotNil(t, svc.notifyUpload)
}

func TestLoadWebhookDocument(t *testing.T) {
	const body = "{ \"version\": 3 }\n"
	const key = "uploaded-object"
	const etag = `"uploaded-etag"`
	const versionID = "uploaded-version"
	modified := time.Unix(1_750_000_000, 0)
	ctrl := gomock.NewController(t)
	client := mockS3.NewMockS3Contract(ctrl)
	svc := Service{store: store.New(store.Config{Bucket: "bucket"}, client, nil)}
	event := webhook.Event{S3Key: key, ExpectedETag: etag, ExpectedVersionID: versionID, MaxDocumentBytes: int64(len(body))}
	client.EXPECT().GetObject(gomock.Any(), &s3.GetObjectInput{
		Bucket: aws.String("bucket"), Key: aws.String(key), IfMatch: aws.String(etag), VersionId: aws.String(versionID),
	}).Return(&s3.GetObjectOutput{
		Body: io.NopCloser(strings.NewReader(body)), ContentLength: aws.Int64(int64(len(body))),
		ContentType: aws.String("application/json"), ETag: aws.String(etag), VersionId: aws.String(versionID), LastModified: &modified,
	}, nil)

	document, err := svc.loadWebhookDocument(t.Context(), event)
	require.NoError(t, err)
	require.Equal(t, webhook.Document{Body: []byte(body), Size: int64(len(body)), ETag: etag, ContentType: "application/json", UploadedAt: modified}, document)

	client.EXPECT().GetObject(gomock.Any(), gomock.Any()).Return(nil, &types.NoSuchKey{})
	_, err = svc.loadWebhookDocument(t.Context(), event)
	require.Error(t, err)
}
