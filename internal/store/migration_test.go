package store

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/require"
)

type migrationProfileHTTPClient func(*http.Request) (*http.Response, error)

func (client migrationProfileHTTPClient) Do(req *http.Request) (*http.Response, error) {
	return client(req)
}

func TestMigrationBucketProfileInspection(t *testing.T) {
	const privateDetail = "internal server diagnostic"
	cases := []struct {
		name, query, body, want string
		status                  int
		transportError          bool
	}{
		{name: "recognized absence responses"},
		{
			name: "denied encryption inspection", query: "encryption", status: http.StatusForbidden,
			body: `<Error><Code>AccessDenied</Code><Message>` + privateDetail + `</Message></Error>`,
			want: "cannot inspect bucket default encryption",
		},
		{
			name: "object lock transport failure", query: "object-lock", transportError: true,
			want: "cannot inspect bucket Object Lock",
		},
		{
			name: "empty encryption configuration", query: "encryption", status: http.StatusOK,
			body: `<ServerSideEncryptionConfiguration/>`, want: "cannot inspect bucket default encryption: empty configuration response",
		},
		{
			name: "missing object lock configuration", query: "object-lock", status: http.StatusOK,
			want: "cannot inspect bucket Object Lock: empty configuration response",
		},
		{
			name: "default encryption configured", query: "encryption", status: http.StatusOK,
			body: `<ServerSideEncryptionConfiguration><Rule><ApplyServerSideEncryptionByDefault><SSEAlgorithm>AES256</SSEAlgorithm></ApplyServerSideEncryptionByDefault></Rule></ServerSideEncryptionConfiguration>`,
			want: "migration requires a bucket without default encryption",
		},
		{
			name: "object lock enabled", query: "object-lock", status: http.StatusOK,
			body: `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`,
			want: "migration requires a bucket without Object Lock",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := s3.New(s3.Options{
				Region:       "us-east-1",
				BaseEndpoint: aws.String("http://s3.example.invalid"),
				UsePathStyle: true,
				Credentials:  credentials.NewStaticCredentialsProvider("fixture", "fixture-secret", ""),
				Retryer:      aws.NopRetryer{},
				HTTPClient: migrationProfileHTTPClient(func(req *http.Request) (*http.Response, error) {
					query := req.URL.Query()
					var status int
					var body string
					switch {
					case tc.query != "" && query.Has(tc.query):
						if tc.transportError {
							return nil, errors.New(privateDetail)
						}
						status, body = tc.status, tc.body
					case query.Has("versioning"):
						status, body = http.StatusOK, `<VersioningConfiguration/>`
					case query.Has("encryption"):
						status, body = http.StatusNotFound, `<Error><Code>ServerSideEncryptionConfigurationNotFoundError</Code></Error>`
					case query.Has("object-lock"):
						status, body = http.StatusNotFound, `<Error><Code>ObjectLockConfigurationNotFoundError</Code></Error>`
					default:
						return nil, errors.New("unexpected profile operation")
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}, nil
				}),
			})
			bucket := migrationBucket{client: client, name: aws.String("bucket")}
			err := bucket.checkProfile(t.Context())
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.want)
			require.NotContains(t, err.Error(), privateDetail)
		})
	}
}

func TestMigrationRejectsUnqualifiedObjectsBeforeCopy(t *testing.T) {
	stamp := time.Date(2025, time.February, 3, 4, 5, 6, 789000000, time.UTC)
	listed := types.Object{LastModified: &stamp, Size: aws.Int64(7), ETag: aws.String(`"original"`)}
	cases := []struct {
		name string
		edit func(*s3.HeadObjectOutput)
		want string
	}{
		{"missing user metadata", func(head *s3.HeadObjectOutput) { head.MissingMeta = aws.Int32(1) }, "incomplete"},
		{"different listing time", func(head *s3.HeadObjectOutput) { head.LastModified = aws.Time(stamp.Add(time.Second)) }, "changed"},
		{"encrypted", func(head *s3.HeadObjectOutput) { head.ServerSideEncryption = types.ServerSideEncryptionAes256 }, "encrypted"},
		{"retention", func(head *s3.HeadObjectOutput) { head.ObjectLockRetainUntilDate = &stamp }, "retention"},
		{"numbered object version", func(head *s3.HeadObjectOutput) { head.VersionId = aws.String("revision") }, "versioned"},
		{"tiered", func(head *s3.HeadObjectOutput) { head.StorageClass = types.StorageClassGlacier }, "unsupported archival"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			head := s3.HeadObjectOutput{
				LastModified: aws.Time(stamp.Truncate(time.Second)), ContentLength: aws.Int64(7), ETag: aws.String(`"original"`),
			}
			tc.edit(&head)
			_, err := inspectMigrationHeaders(listed, &head)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestMigrationRejectsExtraTargetObjects(t *testing.T) {
	target := map[string]migrationObject{"unexpected": {}}
	require.ErrorContains(t, compareMigrationInventories(nil, target, true), "absent from the source")
}
