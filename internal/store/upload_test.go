package store_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/OmniTrustILM/cbom-repository/internal/store"
	mockS3 "github.com/OmniTrustILM/cbom-repository/internal/store/mock"

	cdx "github.com/CycloneDX/cyclonedx-go"
	"github.com/aws/aws-sdk-go-v2/aws"
	manager "github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/smithy-go"
	smithyHTTP "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestStoreUpload(t *testing.T) {
	bucketName := "bucket"

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	okCBOM := cdx.BOM{
		BOMFormat:    cdx.BOMFormat,
		SpecVersion:  cdx.SpecVersion1_6,
		SerialNumber: "urn:uuid:5bd5a7c5-f5f0-40db-a216-d242abba1185",
		Version:      1,
		Metadata: &cdx.Metadata{
			Timestamp: time.Now().String(),
			Authors:   &[]cdx.OrganizationalContact{{Name: "John Doe", Email: "john@doe.com"}},
		},
	}

	tests := map[string]struct {
		key     string
		setup   func(mockCtrl *gomock.Controller, key string) store.Store
		wantErr bool
	}{
		"success": {
			key: "urn:uuid:5bd5a7c5-f5f0-40db-a216-d242abba1185-1",
			setup: func(mockCtrl *gomock.Controller, key string) store.Store {
				s3Mock := mockS3.NewMockS3Contract(mockCtrl)
				s3Manager := mockS3.NewMockS3Manager(mockCtrl)

				s3Manager.EXPECT().UploadObject(
					gomock.Any(),
					gomock.AssignableToTypeOf(&manager.UploadObjectInput{}),
				).DoAndReturn(func(_ context.Context, in *manager.UploadObjectInput, _ ...func(*manager.Options)) (*manager.UploadObjectOutput, error) {
					require.Equal(t, bucketName, *in.Bucket)
					require.Equal(t, key, *in.Key)
					require.Equal(t, "*", *in.IfNoneMatch)
					return &manager.UploadObjectOutput{}, nil
				})

				return store.New(store.Config{Bucket: bucketName}, s3Mock, s3Manager)
			},
			wantErr: false,
		},
		"put object returns error": {
			key: "urn:uuid:5bd5a7c5-f5f0-40db-a216-d242abba1185-5",
			setup: func(mockCtrl *gomock.Controller, key string) store.Store {
				s3Mock := mockS3.NewMockS3Contract(mockCtrl)
				s3Manager := mockS3.NewMockS3Manager(mockCtrl)

				s3Manager.EXPECT().UploadObject(
					gomock.Any(),
					gomock.AssignableToTypeOf(&manager.UploadObjectInput{}),
				).DoAndReturn(func(_ context.Context, in *manager.UploadObjectInput, _ ...func(*manager.Options)) (*manager.UploadObjectOutput, error) {
					require.Equal(t, bucketName, *in.Bucket)
					require.Equal(t, key, *in.Key)
					return &manager.UploadObjectOutput{}, errors.New("abc")
				})

				return store.New(store.Config{Bucket: bucketName}, s3Mock, s3Manager)
			},
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			s := tc.setup(ctrl, tc.key)
			var buf bytes.Buffer
			require.NoError(t, cdx.NewBOMEncoder(&buf, cdx.BOMFileFormatJSON).Encode(&okCBOM))

			meta := store.Metadata{
				Version:     "1",
				CryptoStats: "{}",
			}
			_, err := s.Upload(context.Background(), tc.key, meta, []byte("some bytes"))
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}

}

func TestStoreUploadKeepsUnrelatedConflict(t *testing.T) {
	ctrl := gomock.NewController(t)
	transfer := mockS3.NewMockS3Manager(ctrl)
	conflict := &smithy.OperationError{ServiceID: "S3", OperationName: "CompleteMultipartUpload", Err: &smithyHTTP.ResponseError{
		Response: &smithyHTTP.Response{Response: &http.Response{StatusCode: http.StatusConflict}},
		Err:      &smithy.GenericAPIError{Code: "Conflict"},
	}}
	abort := &smithy.OperationError{ServiceID: "S3", OperationName: "AbortMultipartUpload", Err: &smithy.GenericAPIError{Code: "PreconditionFailed"}}
	transfer.EXPECT().UploadObject(gomock.Any(), gomock.Any()).Return(nil, errors.Join(abort, conflict))
	storage := store.New(store.Config{Bucket: "bucket"}, nil, transfer)

	_, err := storage.Upload(t.Context(), "key", store.Metadata{}, []byte("{}"))
	require.ErrorIs(t, err, conflict)
	require.NotErrorIs(t, err, store.ErrAlreadyExists)
}

func TestStoreUploadRetriesConditionalConflictOnce(t *testing.T) {
	conditionalConflict := &smithy.OperationError{ServiceID: "S3", OperationName: "CompleteMultipartUpload", Err: &smithyHTTP.ResponseError{
		Response: &smithyHTTP.Response{Response: &http.Response{StatusCode: http.StatusConflict}},
		Err:      &smithy.GenericAPIError{Code: "ConditionalRequestConflict"},
	}}
	abort := &smithy.OperationError{ServiceID: "S3", OperationName: "AbortMultipartUpload", Err: io.EOF}
	repeatedConflict := &smithy.GenericAPIError{Code: "ConditionalRequestConflict"}
	for _, test := range []struct {
		name      string
		retryErr  error
		wantError error
	}{
		{name: "success"},
		{name: "already exists on retry", retryErr: &smithy.GenericAPIError{Code: "PreconditionFailed"}, wantError: store.ErrAlreadyExists},
		{name: "conflict persists", retryErr: repeatedConflict, wantError: repeatedConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			transfer := mockS3.NewMockS3Manager(ctrl)
			const contents = "{\"version\":1}"
			consume := func(input *manager.UploadObjectInput) {
				t.Helper()
				body, err := io.ReadAll(input.Body)
				require.NoError(t, err)
				require.Equal(t, contents, string(body))
				require.Equal(t, "*", aws.ToString(input.IfNoneMatch))
			}
			first := transfer.EXPECT().UploadObject(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, input *manager.UploadObjectInput, _ ...func(*manager.Options)) (*manager.UploadObjectOutput, error) {
					consume(input)
					return nil, errors.Join(abort, conditionalConflict)
				})
			transfer.EXPECT().UploadObject(gomock.Any(), gomock.Any()).After(first).
				DoAndReturn(func(_ context.Context, input *manager.UploadObjectInput, _ ...func(*manager.Options)) (*manager.UploadObjectOutput, error) {
					consume(input)
					return &manager.UploadObjectOutput{ETag: aws.String("stored-etag"), VersionID: aws.String("stored-version")}, test.retryErr
				})

			storage := store.New(store.Config{Bucket: "bucket"}, nil, transfer)
			receipt, err := storage.Upload(t.Context(), "key", store.Metadata{}, []byte(contents))
			if test.wantError != nil {
				require.ErrorIs(t, err, test.wantError)
				require.Empty(t, receipt)
				return
			}
			require.NoError(t, err)
			require.Equal(t, store.UploadReceipt{ETag: "stored-etag", VersionID: "stored-version"}, receipt)
		})
	}
}
