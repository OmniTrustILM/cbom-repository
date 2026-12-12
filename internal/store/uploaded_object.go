package store

import (
	"context"
	"errors"
	"io"
	"math"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type UploadedObject struct {
	Body         []byte
	ETag         string
	ContentType  string
	LastModified time.Time
}

// GetUploadedObject reads an upload only if the stored identity still matches its receipt.
func (s Store) GetUploadedObject(ctx context.Context, key string, receipt UploadReceipt, size int64) (UploadedObject, error) {
	if receipt.ETag == "" || size <= 0 || size == math.MaxInt64 {
		return UploadedObject{}, errors.New("invalid upload receipt")
	}
	input := &s3.GetObjectInput{
		Bucket:  aws.String(s.cfg.Bucket),
		Key:     aws.String(key),
		IfMatch: aws.String(receipt.ETag),
	}
	if receipt.VersionID != "" {
		input.VersionId = aws.String(receipt.VersionID)
	}
	result, err := s.s3Client.GetObject(ctx, input)
	if err != nil {
		return UploadedObject{}, err
	}
	if result == nil || result.Body == nil {
		return UploadedObject{}, errors.New("missing stored object")
	}
	defer func() { _ = result.Body.Close() }()

	contentType := aws.ToString(result.ContentType)
	etag := aws.ToString(result.ETag)
	modified := aws.ToTime(result.LastModified)
	if etag != receipt.ETag || aws.ToInt64(result.ContentLength) != size ||
		(receipt.VersionID != "" && aws.ToString(result.VersionId) != receipt.VersionID) ||
		contentType == "" || modified.IsZero() {
		return UploadedObject{}, errors.New("stored object metadata does not match the upload")
	}
	body, err := io.ReadAll(io.LimitReader(result.Body, size+1))
	if err != nil {
		return UploadedObject{}, err
	}
	if int64(len(body)) != size {
		return UploadedObject{}, errors.New("stored object size does not match the upload")
	}
	return UploadedObject{Body: body, ETag: etag, ContentType: contentType, LastModified: modified}, nil
}
