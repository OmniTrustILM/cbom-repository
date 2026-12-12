package store_test

import (
	"io"
	"math"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/OmniTrustILM/cbom-repository/internal/store"
	mockS3 "github.com/OmniTrustILM/cbom-repository/internal/store/mock"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestGetUploadedObjectChecksReceiptAndReadBound(t *testing.T) {
	const body = "{}"
	const etag = `"upload-etag"`
	expected := store.UploadReceipt{ETag: etag}
	size := int64(len(body))
	for _, test := range []struct {
		name   string
		change func(*s3.GetObjectOutput)
	}{
		{name: "matching content"},
		{name: "changed object", change: func(out *s3.GetObjectOutput) { out.ETag = aws.String(`"different-etag"`) }},
		{name: "different reported length", change: func(out *s3.GetObjectOutput) { out.ContentLength = aws.Int64(1) }},
		{name: "oversized body", change: func(out *s3.GetObjectOutput) { out.Body = io.NopCloser(strings.NewReader(body + "\n")) }},
		{name: "missing body", change: func(out *s3.GetObjectOutput) { out.Body = nil }},
		{name: "missing metadata", change: func(out *s3.GetObjectOutput) { out.LastModified = nil }},
		{name: "read failed", change: func(out *s3.GetObjectOutput) { out.Body = io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			client := mockS3.NewMockS3Contract(ctrl)
			st := store.New(store.Config{Bucket: "bucket"}, client, nil)
			result := &s3.GetObjectOutput{
				Body: io.NopCloser(strings.NewReader(body)), ContentLength: aws.Int64(size),
				ContentType: aws.String("application/json"), ETag: aws.String(etag), LastModified: aws.Time(time.Now()),
			}
			if test.change != nil {
				test.change(result)
			}
			client.EXPECT().GetObject(gomock.Any(), &s3.GetObjectInput{
				Bucket: aws.String("bucket"), Key: aws.String("uploaded"), IfMatch: aws.String(etag),
			}).Return(result, nil)
			object, err := st.GetUploadedObject(t.Context(), "uploaded", expected, size)
			if test.change != nil {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, body, string(object.Body))
		})
	}

	st := store.Store{}
	_, err := st.GetUploadedObject(t.Context(), "uploaded", store.UploadReceipt{}, size)
	require.Error(t, err)
	_, err = st.GetUploadedObject(t.Context(), "uploaded", expected, math.MaxInt64)
	require.Error(t, err)
}
