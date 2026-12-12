package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OmniTrustILM/cbom-repository/internal/store"
	mockS3 "github.com/OmniTrustILM/cbom-repository/internal/store/mock"
	"github.com/OmniTrustILM/cbom-repository/internal/webhook"
	"github.com/aws/aws-sdk-go-v2/aws"
	manager "github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyHTTP "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type sharedUploadBucket struct {
	store.S3Contract
	mu            sync.Mutex
	objects       map[string]string
	contendedKey  string
	arrived       chan struct{}
	releaseWrites chan struct{}
}

func (b *sharedUploadBucket) HeadObject(_ context.Context, input *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.objects[*input.Key]; ok {
		return &s3.HeadObjectOutput{}, nil
	}
	return nil, &types.NotFound{}
}

func (b *sharedUploadBucket) ListObjectsV2(_ context.Context, input *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	output := &s3.ListObjectsV2Output{}
	for key := range b.objects {
		if strings.HasPrefix(key, *input.Prefix) {
			output.Contents = append(output.Contents, types.Object{Key: aws.String(key)})
		}
	}
	return output, nil
}

func (b *sharedUploadBucket) UploadObject(ctx context.Context, input *manager.UploadObjectInput, _ ...func(*manager.Options)) (*manager.UploadObjectOutput, error) {
	if *input.Key == b.contendedKey {
		b.arrived <- struct{}{}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-b.releaseWrites:
		}
	}
	if aws.ToString(input.IfNoneMatch) != "*" {
		return nil, fmt.Errorf("upload omitted the conditional create header")
	}
	body, err := io.ReadAll(input.Body)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, exists := b.objects[*input.Key]; exists {
		abort := &smithy.OperationError{ServiceID: "S3", OperationName: "AbortMultipartUpload", Err: &smithyHTTP.ResponseError{
			Response: &smithyHTTP.Response{Response: &http.Response{}},
			Err:      io.EOF,
		}}
		completion := &smithy.OperationError{ServiceID: "S3", OperationName: "CompleteMultipartUpload", Err: &smithyHTTP.ResponseError{
			Response: &smithyHTTP.Response{Response: &http.Response{StatusCode: http.StatusPreconditionFailed}},
			Err:      &smithy.GenericAPIError{Code: "UnknownError"},
		}}
		return nil, fmt.Errorf("multipart upload: %w", errors.Join(abort, completion))
	}
	b.objects[*input.Key] = string(body)
	return &manager.UploadObjectOutput{ETag: aws.String(`"etag"`)}, nil
}

type replicaUploadCase struct {
	name          string
	clientVersion int
	original      bool
	first         int
	versions      []int
}

type uploadOutcome struct {
	upload BOMCreated
	err    error
	body   string
	marker string
	events []webhook.Event
}

func TestUploadAcrossReplicas(t *testing.T) {
	const serial = "urn:uuid:550e8400-e29b-11d4-a716-446655440000"
	svc, err := New(store.Store{}, Config{})
	require.NoError(t, err)

	for _, test := range []replicaUploadCase{
		{name: "explicit version", clientVersion: 1, first: 1, versions: []int{1}},
		{name: "automatic versions", first: 1, versions: []int{1, 2}},
		{name: "original-only listing reserves version one", original: true, first: 2, versions: []int{2, 3}},
	} {
		t.Run(test.name, func(t *testing.T) {
			bucket := &sharedUploadBucket{
				objects:       make(map[string]string),
				contendedKey:  uploadKey(serial, test.first),
				arrived:       make(chan struct{}, 2),
				releaseWrites: make(chan struct{}),
			}
			if test.original {
				bucket.objects[uploadKeyOriginal(serial)] = "original bytes"
			}

			outcomes := uploadFromReplicas(t, svc, bucket, serial, test.clientVersion)
			checkReplicaOutcomes(t, test, bucket, serial, outcomes)
		})
	}
}

func uploadFromReplicas(t *testing.T, svc Service, bucket *sharedUploadBucket, serial string, clientVersion int) []uploadOutcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	results := make(chan uploadOutcome, 2)
	versionField := ""
	if clientVersion != 0 {
		versionField = fmt.Sprintf(`,"version":%d`, clientVersion)
	}
	for i := range 2 {
		replica := svc.WithStore(store.New(store.Config{Bucket: "shared"}, bucket, bucket))
		go func() {
			var result uploadOutcome
			result.marker = fmt.Sprintf("replica-%d", i)
			result.body = fmt.Sprintf(`{"bomFormat":"CycloneDX","specVersion":"1.6","serialNumber":%q%s,"components":[{"type":"application","name":%q}]}`, serial, versionField, result.marker)
			replica.notifyUpload = func(event webhook.Event) { result.events = append(result.events, event) }
			result.upload, result.err = replica.UploadBOM(ctx, io.NopCloser(strings.NewReader(result.body)), "1.6")
			results <- result
		}()
	}

	for range 2 {
		select {
		case <-bucket.arrived:
		case <-ctx.Done():
			t.Fatal("both replicas did not attempt the same key")
		}
	}
	close(bucket.releaseWrites)
	outcomes := make([]uploadOutcome, 0, 2)
	for range 2 {
		select {
		case outcome := <-results:
			outcomes = append(outcomes, outcome)
		case <-ctx.Done():
			t.Fatal("replicas did not complete")
		}
	}
	return outcomes
}

func checkReplicaOutcomes(t *testing.T, test replicaUploadCase, bucket *sharedUploadBucket, serial string, outcomes []uploadOutcome) {
	t.Helper()
	var versions []int
	for _, outcome := range outcomes {
		require.Equal(t, serial, outcome.upload.SerialNumber)
		key := uploadKey(serial, outcome.upload.Version)
		if outcome.err != nil {
			require.NotZero(t, test.clientVersion)
			require.ErrorIs(t, outcome.err, ErrAlreadyExists)
			require.Equal(t, test.clientVersion, outcome.upload.Version)
			require.Empty(t, outcome.events)
			continue
		}
		versions = append(versions, outcome.upload.Version)
		require.Len(t, outcome.events, 1)
		require.Equal(t, key, outcome.events[0].S3Key)
		require.Equal(t, outcome.upload.Version, outcome.events[0].Version)
		if test.clientVersion != 0 {
			require.Equal(t, outcome.body, bucket.objects[key])
		} else {
			require.Contains(t, bucket.objects[key], outcome.marker)
		}
	}
	require.ElementsMatch(t, test.versions, versions)
	if test.original {
		require.Equal(t, "original bytes", bucket.objects[uploadKeyOriginal(serial)])
		require.NotContains(t, bucket.objects, uploadKey(serial, 1))
	}
}

func TestAutomaticUploadConflictBudget(t *testing.T) {
	const serial = "urn:uuid:550e8400-e29b-11d4-a716-446655440000"
	controller := gomock.NewController(t)
	client := mockS3.NewMockS3Contract(controller)
	transfer := mockS3.NewMockS3Manager(controller)
	svc, err := New(store.New(store.Config{Bucket: "shared"}, client, transfer), Config{})
	require.NoError(t, err)
	svc.notifyUpload = func(webhook.Event) { t.Error("a conflicted upload queued a webhook") }
	client.EXPECT().ListObjectsV2(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&s3.ListObjectsV2Output{}, nil).Times(maxVersionUploadAttempts)
	transfer.EXPECT().UploadObject(gomock.Any(), gomock.Any()).
		Return(nil, &smithy.GenericAPIError{Code: "PreconditionFailed"}).Times(maxVersionUploadAttempts)

	body := minimalBOMJSON(t, true, serial, 0, false)
	result, err := svc.UploadBOM(t.Context(), io.NopCloser(strings.NewReader(body)), "1.6")
	require.ErrorIs(t, err, ErrAlreadyExists)
	require.Equal(t, BOMCreated{SerialNumber: serial, Version: 1}, result)
}
