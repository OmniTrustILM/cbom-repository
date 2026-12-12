package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// MigrationResult identifies the verified source inventory and reports the objects copied in this run.
type MigrationResult struct {
	Objects  int
	Copied   int
	Snapshot [sha256.Size]byte
}

type migrationBucket struct {
	client *s3.Client
	name   *string
}

type migrationObject struct {
	ListTime time.Time
	HeadTime time.Time
	Size     int64
	Digest   [sha256.Size]byte
	Headers  migrationHeaders
	etag     string
}

type migrationHeaders struct {
	Metadata                map[string]string
	Tags                    string
	ContentType             *string
	ContentEncoding         *string
	ContentLanguage         *string
	ContentDisposition      *string
	CacheControl            *string
	WebsiteRedirectLocation *string
	Expires                 *time.Time
}

// Migrate verifies or copies an unversioned, unencrypted bundled MinIO bucket to RustFS.
// Apply only creates missing objects. Both buckets must be quiescent during the final verification.
func Migrate(ctx context.Context, sourceConfig, targetConfig Config, apply bool) (MigrationResult, error) {
	source, err := openMigrationBucket(ctx, sourceConfig, "MinIO")
	if err != nil {
		return MigrationResult{}, fmt.Errorf("source bucket: %w", err)
	}
	target, err := openMigrationBucket(ctx, targetConfig, "RustFS")
	if err != nil {
		return MigrationResult{}, fmt.Errorf("target bucket: %w", err)
	}
	return migrateBuckets(ctx, source, target, apply)
}

func migrateBuckets(ctx context.Context, source, target migrationBucket, apply bool) (MigrationResult, error) {
	snapshot, err := source.inventory(ctx)
	if err != nil {
		return MigrationResult{}, fmt.Errorf("source inventory: %w", err)
	}
	existing, err := target.inventory(ctx)
	if err != nil {
		return MigrationResult{}, fmt.Errorf("target inventory: %w", err)
	}
	if err := compareMigrationInventories(snapshot, existing, apply); err != nil {
		return MigrationResult{}, err
	}
	result := MigrationResult{Objects: len(snapshot)}
	for index, key := range slices.Sorted(maps.Keys(snapshot)) {
		if _, present := existing[key]; present {
			continue
		}
		if err := copyMigrationObject(ctx, source, target, key, snapshot[key]); err != nil {
			return MigrationResult{}, fmt.Errorf("copy object %d of %d: %w", index+1, len(snapshot), err)
		}
		result.Copied++
		if result.Copied == 1 {
			if err := target.verifyReplica(ctx, key, snapshot[key]); err != nil {
				return MigrationResult{}, fmt.Errorf("first target replica failed verification: %w. The object may remain in the target. Use a fresh target or follow your approved cleanup procedure", err)
			}
		}
	}
	if err := verifyMigrationSnapshot(ctx, source, target, snapshot); err != nil {
		return MigrationResult{}, err
	}
	manifest, err := json.Marshal(snapshot)
	if err != nil {
		return MigrationResult{}, errors.New("cannot encode verified source inventory")
	}
	result.Snapshot = sha256.Sum256(manifest)
	return result, nil
}

func openMigrationBucket(ctx context.Context, cfg Config, server string) (migrationBucket, error) {
	client, err := NewS3Client(ctx, cfg)
	if err != nil {
		return migrationBucket{}, errors.New("cannot configure S3 client")
	}
	bucket := migrationBucket{client: client, name: aws.String(cfg.Bucket)}
	head, err := bucket.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: bucket.name})
	if err != nil || head == nil {
		return migrationBucket{}, migrationError(ctx, "cannot verify S3 bucket access")
	}
	if server == "MinIO" {
		response, ok := awsmiddleware.GetRawResponse(head.ResultMetadata).(*smithyhttp.Response)
		if !ok || response == nil || !strings.EqualFold(response.Header.Get("Server"), server) {
			return migrationBucket{}, errors.New("source S3 endpoint must identify itself as MinIO")
		}
	} else if err := checkRustFS(ctx, client, cfg.Endpoint); err != nil {
		return migrationBucket{}, err
	}
	if err := bucket.checkProfile(ctx); err != nil {
		return migrationBucket{}, err
	}
	return bucket, nil
}

func checkRustFS(ctx context.Context, client *s3.Client, endpoint string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/health", nil)
	if err != nil {
		return errors.New("cannot construct RustFS health check")
	}
	response, err := client.Options().HTTPClient.Do(request)
	if err != nil {
		return migrationError(ctx, "cannot read RustFS health endpoint")
	}
	defer func() { _ = response.Body.Close() }()
	var status struct {
		Service string
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&status) != nil ||
		status.Service != "rustfs-endpoint" {
		return errors.New("target must identify itself as RustFS at its S3 health endpoint")
	}
	return nil
}

func (bucket migrationBucket) checkProfile(ctx context.Context) error {
	versioning, err := bucket.client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: bucket.name})
	if err != nil || versioning == nil {
		return migrationError(ctx, "cannot determine bucket versioning")
	}
	if versioning.Status != "" || versioning.MFADelete != "" {
		return errors.New("migration requires an unversioned bucket")
	}
	encryption, err := bucket.client.GetBucketEncryption(ctx, &s3.GetBucketEncryptionInput{Bucket: bucket.name})
	switch {
	case err == nil && (encryption == nil || encryption.ServerSideEncryptionConfiguration == nil ||
		len(encryption.ServerSideEncryptionConfiguration.Rules) == 0):
		return migrationError(ctx, "cannot inspect bucket default encryption: empty configuration response")
	case err == nil:
		return migrationError(ctx, "migration requires a bucket without default encryption")
	case !apiCode(err, "ServerSideEncryptionConfigurationNotFoundError"):
		return migrationError(ctx, "cannot inspect bucket default encryption")
	}
	lock, err := bucket.client.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: bucket.name})
	switch {
	case err == nil && (lock == nil || lock.ObjectLockConfiguration == nil ||
		(lock.ObjectLockConfiguration.ObjectLockEnabled == "" && lock.ObjectLockConfiguration.Rule == nil)):
		return migrationError(ctx, "cannot inspect bucket Object Lock: empty configuration response")
	case err == nil:
		return migrationError(ctx, "migration requires a bucket without Object Lock")
	case !apiCode(err, "ObjectLockConfigurationNotFoundError"):
		return migrationError(ctx, "cannot inspect bucket Object Lock")
	}
	return nil
}

func (bucket migrationBucket) inventory(ctx context.Context) (map[string]migrationObject, error) {
	objects := make(map[string]migrationObject)
	seenTokens := make(map[string]bool)
	input := &s3.ListObjectsV2Input{Bucket: bucket.name}
	for {
		page, err := bucket.client.ListObjectsV2(ctx, input)
		if err != nil || page == nil {
			return nil, migrationError(ctx, "cannot list objects")
		}
		for _, listed := range page.Contents {
			key := aws.ToString(listed.Key)
			if key == "" || objects[key].etag != "" {
				return nil, errors.New("listing contains an empty or duplicate key")
			}
			object, err := bucket.inspect(ctx, key, listed)
			if err != nil {
				return nil, fmt.Errorf("inspect object %d: %w", len(objects)+1, err)
			}
			objects[key] = object
		}
		if !aws.ToBool(page.IsTruncated) {
			return objects, nil
		}
		token := aws.ToString(page.NextContinuationToken)
		if token == "" || seenTokens[token] {
			return nil, errors.New("listing contains an invalid continuation token")
		}
		seenTokens[token] = true
		input.ContinuationToken = page.NextContinuationToken
	}
}

func (bucket migrationBucket) inspect(ctx context.Context, key string, listed types.Object) (migrationObject, error) {
	head, err := bucket.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: bucket.name, Key: aws.String(key)})
	if err != nil || head == nil {
		return migrationObject{}, migrationError(ctx, "cannot read object metadata")
	}
	object, err := inspectMigrationHeaders(listed, head)
	if err != nil {
		return migrationObject{}, err
	}
	if object.Headers.Tags, err = bucket.tags(ctx, key); err != nil {
		return migrationObject{}, err
	}
	object.Digest, err = bucket.read(ctx, key, object, io.Discard)
	return object, err
}

func (bucket migrationBucket) verifyReplica(ctx context.Context, key string, expected migrationObject) error {
	page, err := bucket.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket:  bucket.name,
		Prefix:  aws.String(key),
		MaxKeys: aws.Int32(1),
	})
	if err != nil || page == nil {
		return migrationError(ctx, "cannot list the first target replica")
	}
	if len(page.Contents) != 1 || aws.ToString(page.Contents[0].Key) != key {
		return errors.New("first target replica is missing from the S3 listing")
	}
	actual, err := bucket.inspect(ctx, key, page.Contents[0])
	if err != nil {
		return err
	}
	return compareMigrationObject(expected, actual)
}

func inspectMigrationHeaders(listed types.Object, head *s3.HeadObjectOutput) (migrationObject, error) {
	expires, expiresOK := copyExpires(head.ExpiresString)
	switch {
	case listed.LastModified == nil || head.LastModified == nil || listed.LastModified.IsZero() || head.LastModified.IsZero() ||
		listed.Size == nil || head.ContentLength == nil || aws.ToString(head.ETag) == "" || aws.ToInt32(head.MissingMeta) != 0:
		return migrationObject{}, errors.New("object has incomplete listing or HEAD metadata")
	case *listed.Size != *head.ContentLength || aws.ToString(listed.ETag) != *head.ETag ||
		!listed.LastModified.Truncate(time.Second).Equal(*head.LastModified):
		return migrationObject{}, errors.New("object changed between listing and HEAD, or has incompatible timestamps")
	case *head.ContentLength < 0 || *head.ContentLength > maxSingleCopyBytes:
		return migrationObject{}, errors.New("object size falls outside the supported single PUT range")
	case head.ServerSideEncryption != "" || head.SSEKMSKeyId != nil || head.SSECustomerAlgorithm != nil ||
		head.SSECustomerKeyMD5 != nil || aws.ToBool(head.BucketKeyEnabled):
		return migrationObject{}, errors.New("server-side encrypted objects require a different migration profile")
	case head.VersionId != nil && *head.VersionId != "null", aws.ToBool(head.DeleteMarker), head.ObjectLockMode != "",
		head.ObjectLockRetainUntilDate != nil, head.ObjectLockLegalHoldStatus != "", head.ObjectLockEventHold != "",
		head.ObjectLockEventHoldDurationDays != nil, head.ObjectLockEventHoldDurationYears != nil:
		return migrationObject{}, errors.New("versioned objects or retention settings require a different migration profile")
	case head.ArchiveStatus != "", head.Restore != nil, head.Expiration != nil, !expiresOK,
		head.StorageClass != "" && head.StorageClass != types.StorageClassStandard:
		return migrationObject{}, errors.New("object has unsupported archival, expiration, or storage settings")
	}
	return migrationObject{
		ListTime: listed.LastModified.UTC(),
		HeadTime: head.LastModified.UTC(),
		Size:     *head.ContentLength,
		etag:     *head.ETag,
		Headers: migrationHeaders{
			Metadata:                head.Metadata,
			ContentType:             head.ContentType,
			ContentEncoding:         head.ContentEncoding,
			ContentLanguage:         head.ContentLanguage,
			ContentDisposition:      head.ContentDisposition,
			CacheControl:            head.CacheControl,
			WebsiteRedirectLocation: head.WebsiteRedirectLocation,
			Expires:                 expires,
		},
	}, nil
}

func (bucket migrationBucket) tags(ctx context.Context, key string) (string, error) {
	output, err := bucket.client.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: bucket.name, Key: aws.String(key)})
	if err != nil || output == nil {
		return "", migrationError(ctx, "cannot read object tags")
	}
	values := make(url.Values, len(output.TagSet))
	for _, tag := range output.TagSet {
		if tag.Key == nil || tag.Value == nil || values.Has(*tag.Key) {
			return "", errors.New("object has incomplete or duplicate tags")
		}
		values.Set(*tag.Key, *tag.Value)
	}
	return values.Encode(), nil
}

func (bucket migrationBucket) read(ctx context.Context, key string, object migrationObject, out io.Writer) ([sha256.Size]byte, error) {
	response, err := bucket.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket:  bucket.name,
		Key:     aws.String(key),
		IfMatch: aws.String(object.etag),
	})
	if err != nil || response == nil || response.Body == nil {
		return [sha256.Size]byte{}, migrationError(ctx, "cannot read listed object bytes")
	}
	hash := sha256.New()
	size, readErr := io.Copy(io.MultiWriter(hash, out), io.LimitReader(response.Body, object.Size+1))
	closeErr := response.Body.Close()
	if readErr != nil || closeErr != nil || size != object.Size {
		return [sha256.Size]byte{}, migrationError(ctx, "cannot read the full listed object")
	}
	return [sha256.Size]byte(hash.Sum(nil)), nil
}

func copyMigrationObject(ctx context.Context, source, target migrationBucket, key string, object migrationObject) error {
	file, err := os.CreateTemp("", "cbom-migrate-*")
	if err != nil {
		return errors.New("cannot create temporary object file")
	}
	defer func() {
		_ = file.Close()
		_ = os.Remove(file.Name())
	}()
	digest, err := source.read(ctx, key, object, file)
	if err != nil {
		return err
	}
	if digest != object.Digest {
		return errors.New("source object bytes changed after inventory")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return errors.New("cannot rewind temporary object")
	}
	return target.put(ctx, key, object, file)
}

func (bucket migrationBucket) put(ctx context.Context, key string, object migrationObject, body io.Reader) error {
	headers := object.Headers
	input := &s3.PutObjectInput{
		Bucket:                  bucket.name,
		Key:                     aws.String(key),
		Body:                    body,
		ContentLength:           aws.Int64(object.Size),
		IfNoneMatch:             aws.String("*"),
		Metadata:                headers.Metadata,
		ContentType:             headers.ContentType,
		ContentEncoding:         headers.ContentEncoding,
		ContentLanguage:         headers.ContentLanguage,
		ContentDisposition:      headers.ContentDisposition,
		CacheControl:            headers.CacheControl,
		WebsiteRedirectLocation: headers.WebsiteRedirectLocation,
		Expires:                 headers.Expires,
	}
	if headers.Tags != "" {
		input.Tagging = aws.String(headers.Tags)
	}
	_, err := bucket.client.PutObject(ctx, input, func(options *s3.Options) {
		options.Retryer = aws.NopRetryer{}
		options.APIOptions = append(options.APIOptions,
			smithyhttp.SetHeaderValue("x-minio-source-replication-request", "true"),
			smithyhttp.SetHeaderValue("x-minio-source-version-id", "null"),
			smithyhttp.SetHeaderValue("x-minio-source-mtime", object.ListTime.Format(time.RFC3339Nano)),
			smithyhttp.SetHeaderValue("x-amz-replication-status", "REPLICA"),
		)
	})
	if err != nil {
		return migrationError(ctx, "cannot create target replica; rerun to inventory and verify the outcome")
	}
	return nil
}

func compareMigrationInventories(source, target map[string]migrationObject, allowMissing bool) error {
	for key, actual := range target {
		expected, ok := source[key]
		if !ok {
			return errors.New("target contains an object absent from the source")
		}
		if err := compareMigrationObject(expected, actual); err != nil {
			return err
		}
	}
	if !allowMissing && len(source) != len(target) {
		return errors.New("target is missing source objects; run with --apply to copy them")
	}
	return nil
}

func compareMigrationObject(expected, actual migrationObject) error {
	switch {
	case !expected.ListTime.Equal(actual.ListTime) || !expected.HeadTime.Equal(actual.HeadTime):
		return errors.New("target object differs in LIST or HEAD timestamp")
	case expected.Size != actual.Size || expected.Digest != actual.Digest:
		return errors.New("target object differs in bytes")
	case !reflect.DeepEqual(expected.Headers, actual.Headers):
		return errors.New("target object differs in metadata")
	}
	return nil
}

func verifyMigrationSnapshot(ctx context.Context, source, target migrationBucket, snapshot map[string]migrationObject) error {
	verifiedSource, err := source.inventory(ctx)
	if err != nil {
		return fmt.Errorf("final source inventory: %w", err)
	}
	if !reflect.DeepEqual(snapshot, verifiedSource) {
		return errors.New("source inventory changed during migration")
	}
	verifiedTarget, err := target.inventory(ctx)
	if err != nil {
		return fmt.Errorf("final target inventory: %w", err)
	}
	return compareMigrationInventories(snapshot, verifiedTarget, false)
}

func migrationError(ctx context.Context, description string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New(description)
}
