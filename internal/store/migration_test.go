package store

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/require"
)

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
