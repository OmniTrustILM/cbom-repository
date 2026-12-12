package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
)

// RecountS3 is the maintenance command's storage contract.
type RecountS3 interface {
	s3.ListObjectsV2APIClient
	HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	CopyObject(context.Context, *s3.CopyObjectInput, ...func(*s3.Options)) (*s3.CopyObjectOutput, error)
	GetBucketOwnershipControls(context.Context, *s3.GetBucketOwnershipControlsInput, ...func(*s3.Options)) (*s3.GetBucketOwnershipControlsOutput, error)
	GetObjectLockConfiguration(context.Context, *s3.GetObjectLockConfigurationInput, ...func(*s3.Options)) (*s3.GetObjectLockConfigurationOutput, error)
	GetBucketEncryption(context.Context, *s3.GetBucketEncryptionInput, ...func(*s3.Options)) (*s3.GetBucketEncryptionOutput, error)
}

type RecountProfile string

const (
	RecountAWS   RecountProfile = "aws"
	RecountMinIO RecountProfile = "minio"
)

const maxSingleCopyBytes = 5 * 1024 * 1024 * 1024

var ErrRecountChanged = errors.New("object changed")

type RecountStore struct {
	client RecountS3
	bucket string
}

func NewRecount(bucket string, client RecountS3) RecountStore {
	return RecountStore{client: client, bucket: bucket}
}

// Walk lists current keys only. A malformed or repeated continuation token makes the
// inventory incomplete and must prevent apply.
func (s RecountStore) Walk(ctx context.Context, visit func(string) error) error {
	input := &s3.ListObjectsV2Input{Bucket: aws.String(s.bucket)}
	seenTokens := make(map[string]bool)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := s.client.ListObjectsV2(ctx, input)
		if err != nil || page == nil {
			return recountError(ctx, "cannot list recount inventory")
		}
		for _, object := range page.Contents {
			if err := visit(aws.ToString(object.Key)); err != nil {
				return err
			}
		}
		if !aws.ToBool(page.IsTruncated) {
			return nil
		}
		token := aws.ToString(page.NextContinuationToken)
		if token == "" || seenTokens[token] {
			return errors.New("incomplete recount listing: invalid continuation token")
		}
		seenTokens[token] = true
		input.ContinuationToken = page.NextContinuationToken
	}
}

func (s RecountStore) Inspect(ctx context.Context, key string) (*s3.HeadObjectOutput, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	switch {
	case err == nil && out != nil:
		return out, nil
	case apiCode(err, "NotFound", "NoSuchKey", "404"):
		return nil, ErrNotFound
	default:
		return nil, recountError(ctx, "cannot read current object metadata")
	}
}

// SameRecountObject compares the current revisions and their metadata. S3 ETags alone
// do not identify metadata-only edits, and HEAD timestamps have whole-second precision.
func SameRecountObject(first, second *s3.HeadObjectOutput) bool {
	before, after := *first, *second
	before.ResultMetadata, after.ResultMetadata = middleware.Metadata{}, middleware.Metadata{}
	return reflect.DeepEqual(before, after)
}

// Read opens the current object only while its ETag matches the inspected snapshot.
func (s RecountStore) Read(ctx context.Context, key string, head *s3.HeadObjectOutput) (io.ReadCloser, error) {
	if aws.ToString(head.ETag) == "" {
		return nil, ErrRecountChanged
	}
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket:  aws.String(s.bucket),
		Key:     aws.String(key),
		IfMatch: head.ETag,
	})
	switch {
	case apiCode(err, "NotFound", "NoSuchKey", "404", "PreconditionFailed", "412"):
		return nil, ErrRecountChanged
	case err != nil || out == nil || out.Body == nil:
		return nil, recountError(ctx, "cannot read current object body")
	}
	if aws.ToString(out.ETag) != aws.ToString(head.ETag) || aws.ToInt64(out.ContentLength) != aws.ToInt64(head.ContentLength) {
		_ = out.Body.Close()
		return nil, ErrRecountChanged
	}
	return out.Body, nil
}

// RecountWriter can be created only after the backend profile's bucket checks succeed.
type RecountWriter struct {
	store   RecountStore
	profile RecountProfile
}

func (s RecountStore) PrepareApply(ctx context.Context, profile RecountProfile) (RecountWriter, error) {
	bucket := aws.String(s.bucket)
	switch profile {
	case RecountAWS:
		out, err := s.client.GetBucketOwnershipControls(ctx, &s3.GetBucketOwnershipControlsInput{Bucket: bucket})
		if err != nil || out == nil || out.OwnershipControls == nil || len(out.OwnershipControls.Rules) != 1 ||
			out.OwnershipControls.Rules[0].ObjectOwnership != types.ObjectOwnershipBucketOwnerEnforced {
			return RecountWriter{}, recountError(ctx, "recount requires AWS BucketOwnerEnforced ownership")
		}
	case RecountMinIO:
		_, err := s.client.GetBucketEncryption(ctx, &s3.GetBucketEncryptionInput{Bucket: bucket})
		if !apiCode(err, "ServerSideEncryptionConfigurationNotFoundError") {
			return RecountWriter{}, recountError(ctx, "recount requires MinIO without bucket default encryption")
		}
	default:
		return RecountWriter{}, errors.New("unsupported recount storage profile")
	}

	_, err := s.client.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: bucket})
	if !apiCode(err, "ObjectLockConfigurationNotFoundError") {
		return RecountWriter{}, recountError(ctx, "recount requires a bucket without Object Lock")
	}
	return RecountWriter{store: s, profile: profile}, nil
}

// RecountMarker identifies a present marker, including one whose value is empty.
func RecountMarker(metadata map[string]string) (value string, present bool) {
	for key, marker := range metadata {
		if strings.EqualFold(key, MetaCryptoStatsVersionKey) {
			if present && marker != value {
				return "", true
			}
			value, present = marker, true
		}
	}
	return value, present
}

// UnsupportedReason reports object settings that the writer cannot preserve.
func (w RecountWriter) UnsupportedReason(head *s3.HeadObjectOutput) string {
	_, expiresOK := copyExpires(head.ExpiresString)
	switch {
	case head.ContentLength == nil || *head.ContentLength < 0 || *head.ContentLength > maxSingleCopyBytes:
		return "object size is unknown or exceeds the single-copy limit"
	case aws.ToString(head.ETag) == "" || head.LastModified == nil || aws.ToInt32(head.MissingMeta) != 0:
		return "incomplete object metadata"
	case head.ObjectLockMode != "" || head.ObjectLockRetainUntilDate != nil || head.ObjectLockLegalHoldStatus != "" ||
		head.ObjectLockEventHold != "" || head.ObjectLockEventHoldDurationDays != nil || head.ObjectLockEventHoldDurationYears != nil:
		return "object has retention or a legal hold"
	case head.ReplicationStatus != "":
		return "object has a replication status"
	case head.ArchiveStatus != "" || head.Restore != nil || head.Expiration != nil:
		return "object is archived, restored or subject to expiration"
	case !w.supportedStorageClass(head.StorageClass):
		return "unsupported storage class"
	case !w.supportedEncryption(head):
		return "unsupported server-side encryption"
	case !expiresOK:
		return "object has an Expires header that cannot be preserved"
	}
	return ""
}

func copyExpires(header *string) (*time.Time, bool) {
	if header == nil {
		return nil, true
	}
	expires, err := time.Parse(http.TimeFormat, *header)
	if err != nil || expires.Format(http.TimeFormat) != *header {
		return nil, false
	}
	return &expires, true
}

func (w RecountWriter) supportedStorageClass(class types.StorageClass) bool {
	switch class {
	case "", types.StorageClassStandard:
		return true
	case types.StorageClassStandardIa, types.StorageClassReducedRedundancy:
		return w.profile == RecountAWS
	default:
		return false
	}
}

func (w RecountWriter) supportedEncryption(head *s3.HeadObjectOutput) bool {
	if head.SSECustomerAlgorithm != nil || head.SSECustomerKeyMD5 != nil || head.SSEKMSKeyId != nil || aws.ToBool(head.BucketKeyEnabled) {
		return false
	}
	return (w.profile == RecountAWS && head.ServerSideEncryption == types.ServerSideEncryptionAes256) ||
		(w.profile == RecountMinIO && head.ServerSideEncryption == "")
}

// Rewrite rechecks the full snapshot after pacing and immediately before the copy.
// Neither the source URL nor the request pins an old S3 version: the current key must
// match both the source guard and, where supported, the destination guard.
func (w RecountWriter) Rewrite(
	ctx context.Context,
	key string,
	snapshot *s3.HeadObjectOutput,
	stats, version string,
	truncated bool,
	digest [sha256.Size]byte,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := w.store.Inspect(ctx, key)
	if errors.Is(err, ErrNotFound) {
		return ErrRecountChanged
	}
	if err != nil {
		return err
	}
	_, marked := RecountMarker(current.Metadata)
	if marked || !SameRecountObject(snapshot, current) {
		return ErrRecountChanged
	}
	if reason := w.UnsupportedReason(current); reason != "" {
		return errors.New(reason)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	metadata := recountMetadata(current.Metadata, stats, version, truncated)
	input := w.copyInput(key, current, metadata)
	output, err := w.store.client.CopyObject(ctx, input, func(options *s3.Options) {
		options.Retryer = aws.NopRetryer{}
	})
	if err == nil && output != nil && output.CopyObjectResult != nil &&
		aws.ToString(output.CopyObjectResult.ETag) != "" {
		return nil
	}

	// A request may have committed even if the response was lost or canceled. Refresh
	// the current key once using a bounded read-only context. A second copy could replay it.
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	after, headErr := w.store.Inspect(checkCtx, key)
	if headErr == nil && w.copyConfirmed(checkCtx, key, current, after, metadata, digest) {
		return nil
	}
	if (headErr == nil || errors.Is(headErr, ErrNotFound)) &&
		apiCode(err, "NotFound", "NoSuchKey", "404", "PreconditionFailed", "412", "ConditionalRequestConflict") {
		return ErrRecountChanged
	}
	return errors.New("copy outcome could not be confirmed")
}

func recountMetadata(original map[string]string, stats, version string, truncated bool) map[string]string {
	metadata := make(map[string]string, len(original)+3)
	for key, value := range original {
		switch strings.ToLower(key) {
		case MetaCryptoStatsKey, MetaCryptoStatsTruncatedKey:
		default:
			metadata[key] = value
		}
	}
	metadata[MetaCryptoStatsKey] = stats
	metadata[MetaCryptoStatsVersionKey] = version
	if truncated {
		metadata[MetaCryptoStatsTruncatedKey] = "true"
	}
	return metadata
}

func (w RecountWriter) copyInput(key string, head *s3.HeadObjectOutput, metadata map[string]string) *s3.CopyObjectInput {
	expires, _ := copyExpires(head.ExpiresString)
	input := &s3.CopyObjectInput{
		Bucket:                  aws.String(w.store.bucket),
		Key:                     aws.String(key),
		CopySource:              aws.String(url.PathEscape(w.store.bucket) + "/" + url.PathEscape(key)),
		CopySourceIfMatch:       head.ETag,
		Metadata:                metadata,
		MetadataDirective:       types.MetadataDirectiveReplace,
		TaggingDirective:        types.TaggingDirectiveCopy,
		CacheControl:            head.CacheControl,
		ContentDisposition:      head.ContentDisposition,
		ContentEncoding:         head.ContentEncoding,
		ContentLanguage:         head.ContentLanguage,
		ContentType:             head.ContentType,
		Expires:                 expires,
		WebsiteRedirectLocation: head.WebsiteRedirectLocation,
		StorageClass:            head.StorageClass,
		ServerSideEncryption:    head.ServerSideEncryption,
	}
	if w.profile == RecountAWS {
		input.IfMatch = head.ETag
	}
	return input
}

func (w RecountWriter) copyConfirmed(
	ctx context.Context,
	key string,
	before, after *s3.HeadObjectOutput,
	metadata map[string]string,
	digest [sha256.Size]byte,
) bool {
	if !maps.Equal(after.Metadata, metadata) || w.UnsupportedReason(after) != "" ||
		aws.ToInt64(before.ContentLength) != aws.ToInt64(after.ContentLength) ||
		!reflect.DeepEqual(copyProperties(w.copyInput(key, before, nil)), copyProperties(w.copyInput(key, after, nil))) {
		return false
	}
	body, err := w.store.Read(ctx, key, after)
	if err != nil {
		return false
	}
	defer func() { _ = body.Close() }()
	hasher := sha256.New()
	_, err = io.Copy(hasher, body)
	return err == nil && [sha256.Size]byte(hasher.Sum(nil)) == digest
}

// Compare properties independently of ETag. A multipart source can have identical
// copied bytes and a different ETag after the single-copy rewrite.
func copyProperties(input *s3.CopyObjectInput) *s3.CopyObjectInput {
	input.CopySourceIfMatch, input.IfMatch = nil, nil
	if input.StorageClass == types.StorageClassStandard {
		input.StorageClass = ""
	}
	return input
}

func apiCode(err error, codes ...string) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	for _, code := range codes {
		if strings.EqualFold(apiErr.ErrorCode(), code) {
			return true
		}
	}
	return false
}

func recountError(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", message, err)
	}
	return errors.New(message)
}
