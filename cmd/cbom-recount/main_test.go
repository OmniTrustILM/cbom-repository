package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OmniTrustILM/cbom-repository/internal/store"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"
)

const (
	testURN      = "urn:uuid:9c5037f6-bbf0-4d21-a0a9-c5c0177f52f6"
	testModified = "Tue, 01 Dec 2026 10:00:00 GMT"
	testETag     = `"old"`
	testBody     = `{"bomFormat":"CycloneDX","specVersion":"1.6","version":1}`
	applyWarning = "every rewritten object will reappear in every consumer's next GET /v1/bom run"
)

var applyArgs = []string{"--apply", "--storage-profile=chart-minio"}

type bucketObject struct {
	marker   string
	modified string
}

type testBucket struct {
	objects        map[string]bucketObject
	server         string
	denyBucketHead bool
	denyListing    bool
	copyResponse   func(string) int
	gets           int
	copies         int
}

func (b *testBucket) Do(r *http.Request) (*http.Response, error) {
	out := httptest.NewRecorder()
	b.serveHTTP(out, r)
	return out.Result(), nil
}

func (b *testBucket) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if b.server != "" {
		w.Header().Set("Server", b.server)
	}
	switch {
	case r.Method == http.MethodHead && r.URL.Path == "/bucket":
		if b.denyBucketHead {
			writeS3Error(w, http.StatusForbidden, "AccessDenied")
		}
	case r.URL.Query().Has("list-type"):
		if b.denyListing {
			writeS3Error(w, http.StatusForbidden, "AccessDenied")
			return
		}
		_, _ = io.WriteString(w, "<ListBucketResult>")
		for _, revision := range []string{"1", "2", "original"} {
			key := testURN + "-" + revision
			if _, ok := b.objects[key]; ok {
				_, _ = fmt.Fprintf(w, "<Contents><Key>%s</Key></Contents>", key)
			}
		}
		_, _ = io.WriteString(w, "</ListBucketResult>")
	case r.URL.Query().Has("encryption"):
		writeS3Error(w, http.StatusNotFound, "ServerSideEncryptionConfigurationNotFoundError")
	case r.URL.Query().Has("object-lock"):
		writeS3Error(w, http.StatusNotFound, "ObjectLockConfigurationNotFoundError")
	default:
		b.serveObject(w, r)
	}
}

func (b *testBucket) serveObject(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/bucket/")
	obj, ok := b.objects[key]
	if !ok {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey")
		return
	}
	switch r.Method {
	case http.MethodHead, http.MethodGet:
		w.Header().Set("ETag", testETag)
		w.Header().Set("Last-Modified", obj.modified)
		w.Header().Set("Content-Length", fmt.Sprint(len(testBody)))
		if obj.marker != "" {
			w.Header().Set("x-amz-meta-crypto-stats-version", obj.marker)
		}
		if r.Method == http.MethodGet {
			b.gets++
			_, _ = io.WriteString(w, testBody)
		}
	case http.MethodPut:
		b.copies++
		if b.copyResponse != nil {
			if status := b.copyResponse(key); status != http.StatusOK {
				writeS3Error(w, status, "InternalError")
				return
			}
		}
		b.objects[key] = bucketObject{
			marker:   r.Header.Get("x-amz-meta-crypto-stats-version"),
			modified: "Tue, 01 Dec 2026 10:00:01 GMT",
		}
		_, _ = io.WriteString(w, `<CopyObjectResult><ETag>"new"</ETag></CopyObjectResult>`)
	default:
		writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

func writeS3Error(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", code)
}

func setupBucket(t *testing.T, revisions ...string) *testBucket {
	t.Helper()
	b := &testBucket{server: "MinIO", objects: make(map[string]bucketObject)}
	for _, revision := range revisions {
		b.objects[testURN+"-"+revision] = bucketObject{modified: testModified}
	}
	t.Setenv("APP_S3_REGION", "us-east-1")
	t.Setenv("APP_S3_BUCKET", "bucket")
	t.Setenv("APP_S3_ACCESS_KEY", "test-key")
	t.Setenv("APP_S3_SECRET_KEY", "test-secret")
	t.Setenv("APP_S3_ENDPOINT", "http://minio.test:9000")
	t.Setenv("APP_S3_USE_PATH_STYLE", "true")
	return b
}

func (b *testBucket) run(ctx context.Context, args []string, out io.Writer, wait func(context.Context, time.Duration) error) error {
	return run(ctx, args, out, wait, func(ctx context.Context, cfg store.Config) (*s3.Client, error) {
		client, err := store.NewS3Client(ctx, cfg)
		if err != nil {
			return nil, err
		}
		return s3.New(client.Options(), func(o *s3.Options) { o.HTTPClient = b }), nil
	})
}

func TestDryRunDoesNotReadBodiesOrWriteObjects(t *testing.T) {
	b := setupBucket(t, "1", "2", "original")
	b.objects[testURN+"-2"] = bucketObject{marker: "2", modified: testModified}
	b.objects[testURN+"-original"] = bucketObject{marker: "future", modified: testModified}
	t.Setenv("APP_HTTP_PORT", "invalid for the service")
	for _, args := range [][]string{nil, {"--dry-run"}} {
		var out bytes.Buffer
		require.NoError(t, b.run(t.Context(), args, &out, waitForRewrite))
		require.Contains(t, out.String(), "inventory candidates=1 current=1 other=1 skipped=0")

		require.Zero(t, b.gets)
		require.Zero(t, b.copies)
		require.Equal(t, map[string]bucketObject{
			testURN + "-1":        {modified: testModified},
			testURN + "-2":        {marker: "2", modified: testModified},
			testURN + "-original": {marker: "future", modified: testModified},
		}, b.objects)
	}
}

func TestApplyPrintsInventoryAndWarningBeforeCopy(t *testing.T) {
	b := setupBucket(t, "original")
	var out bytes.Buffer
	var firstCopyOutput string
	b.copyResponse = func(string) int {
		firstCopyOutput = out.String()
		return http.StatusOK
	}
	require.NoError(t, b.run(t.Context(), applyArgs, &out, waitForRewrite))
	require.Equal(t, 1, b.copies)
	require.Contains(t, firstCopyOutput, "inventory candidates=1 current=0 other=0 skipped=0")
	require.Contains(t, firstCopyOutput, applyWarning)
	require.Contains(t, out.String(), "apply rewritten=1 skipped=0 failed=0 unprocessed=0")
}

func TestInvalidOptionsFailBeforeReadingEnvironment(t *testing.T) {
	t.Setenv("APP_S3_REGION", "")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--dry-run", "--apply"}, "mutually exclusive"},
		{[]string{"--apply"}, "--storage-profile=chart-minio"},
		{[]string{"--apply", "--storage-profile=aws"}, "--storage-profile=chart-minio"},
		{[]string{"--storage-profile=chart-minio"}, "requires --apply"},
		{[]string{"--max-rewrites-per-second=0"}, "positive"},
		{[]string{"--max-rewrites-per-second=-1"}, "positive"},
		{[]string{"--max-rewrites-per-second=NaN"}, "positive"},
		{[]string{"--max-rewrites-per-second=Inf"}, "positive"},
		{[]string{"--max-rewrites-per-second=1e-50"}, "positive"},
		{[]string{"unused-positional"}, "unexpected"},
		{[]string{"--max-bom-bytes=20971520"}, "requires --apply"},
		{[]string{"--dry-run", "--max-bom-bytes=1"}, "requires --apply"},
		{[]string{"--apply", "--storage-profile=chart-minio", "--max-bom-bytes=0"}, "positive"},
		{[]string{"--apply", "--storage-profile=chart-minio", "--max-bom-bytes=-1"}, "positive"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			require.ErrorContains(t, run(t.Context(), tc.args, io.Discard, waitForRewrite, nil), tc.want)
		})
	}
	var out bytes.Buffer
	require.NoError(t, run(t.Context(), []string{"--help"}, &out, waitForRewrite, nil))
	require.Contains(t, out.String(), "max-rewrites-per-second")
}

func TestInvalidS3EnvironmentFailsBeforeConnecting(t *testing.T) {
	for _, tc := range []struct {
		key   string
		value string
	}{
		{"APP_S3_USE_PATH_STYLE", "invalid"},
		{"APP_S3_REGION", " "},
	} {
		t.Run(tc.key, func(t *testing.T) {
			setupBucket(t)
			t.Setenv(tc.key, tc.value)
			var connected bool
			err := run(t.Context(), nil, io.Discard, waitForRewrite, func(context.Context, store.Config) (*s3.Client, error) {
				connected = true
				return nil, io.ErrClosedPipe
			})
			require.ErrorContains(t, err, tc.key)
			require.False(t, connected)
		})
	}
}

func TestS3ClientSetupErrorHidesUnderlyingDetail(t *testing.T) {
	setupBucket(t)
	var out bytes.Buffer
	err := run(t.Context(), applyArgs, &out, waitForRewrite, func(context.Context, store.Config) (*s3.Client, error) {
		return nil, io.ErrClosedPipe
	})
	require.EqualError(t, err, "cannot configure S3 client")
	require.Empty(t, out.String())
}

func TestApplyRequiresChartMinIOEndpoint(t *testing.T) {
	b := setupBucket(t, "1")
	b.server = "AmazonS3"
	require.ErrorContains(t, b.run(t.Context(), applyArgs, io.Discard, waitForRewrite), "MinIO")
	for _, endpoint := range []string{"", "https://s3.us-east-1.amazonaws.com.", "https://s3.cn-north-1.amazonaws.com.cn", "https://s3.us-east-1.api.aws"} {
		t.Setenv("APP_S3_ENDPOINT", endpoint)
		require.ErrorContains(t, b.run(t.Context(), applyArgs, io.Discard, waitForRewrite), "APP_S3_ENDPOINT")
	}
	require.Zero(t, b.gets)
	require.Zero(t, b.copies)
}

func TestApplyRequiresBucketAccess(t *testing.T) {
	b := setupBucket(t, "1")
	b.denyBucketHead = true
	var out bytes.Buffer
	require.EqualError(t, b.run(t.Context(), applyArgs, &out, waitForRewrite), "cannot verify MinIO bucket access")
	require.Empty(t, out.String())
	require.Zero(t, b.gets)
	require.Zero(t, b.copies)
}

func TestApplyPreflightFailureLeavesObjectsUnchanged(t *testing.T) {
	b := setupBucket(t, "1")
	b.denyListing = true
	var out bytes.Buffer
	require.ErrorContains(t, b.run(t.Context(), applyArgs, &out, waitForRewrite), "inventory")
	require.Empty(t, out.String())
	require.Zero(t, b.copies)
}

func TestApplyOutputFailurePreventsCopy(t *testing.T) {
	for _, prefix := range []string{"inventory", "warning"} {
		t.Run(prefix, func(t *testing.T) {
			b := setupBucket(t, "1")
			require.ErrorContains(t, b.run(t.Context(), applyArgs, rejectingOutput(prefix), waitForRewrite), "output")
			require.Zero(t, b.copies)
		})
	}
}

func TestApplySummaryOutputFailureAfterSuccessfulCopy(t *testing.T) {
	b := setupBucket(t, "1")
	err := b.run(t.Context(), applyArgs, rejectingOutput("apply"), waitForRewrite)
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.ErrorContains(t, err, "cannot write apply output")
	require.Equal(t, 1, b.copies)
	require.Equal(t, "2", b.objects[testURN+"-1"].marker)
}

type rejectingOutput string

func (o rejectingOutput) Write(p []byte) (int, error) {
	if strings.HasPrefix(strings.ToLower(string(p)), string(o)) {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func TestApplyFailsOversizedRevisionBeforeReadingOrCopying(t *testing.T) {
	b := setupBucket(t, "1")
	args := append([]string{"--max-bom-bytes=1"}, applyArgs...)
	var out bytes.Buffer
	require.ErrorContains(t, b.run(t.Context(), args, &out, waitForRewrite), "failed for 1")
	require.Contains(t, out.String(), "apply rewritten=0 skipped=0 failed=1 unprocessed=0")
	require.Zero(t, b.gets)
	require.Zero(t, b.copies)
	require.Equal(t, bucketObject{modified: testModified}, b.objects[testURN+"-1"])
}

func TestApplyPacesAttemptsAfterCopyCompletion(t *testing.T) {
	for _, tc := range []struct {
		rate     string
		interval time.Duration
	}{
		{"", time.Second},
		{"3", 333333334 * time.Nanosecond},
		{"0.5", 2 * time.Second},
	} {
		t.Run(tc.rate, func(t *testing.T) {
			b := setupBucket(t, "1", "2", "original")
			args := append([]string(nil), applyArgs...)
			if tc.rate != "" {
				args = append(args, "--max-rewrites-per-second="+tc.rate)
			}
			var clock time.Duration
			var startTimes []time.Duration
			b.copyResponse = func(key string) int {
				startTimes = append(startTimes, clock)
				if strings.HasSuffix(key, "-1") {
					clock += 5 * time.Second
					return http.StatusInternalServerError
				}
				clock += 270 * time.Millisecond
				return http.StatusOK
			}
			wait := func(_ context.Context, d time.Duration) error {
				clock += d
				return nil
			}
			var out bytes.Buffer
			require.ErrorContains(t, b.run(t.Context(), args, &out, wait), "failed for 1")
			require.Equal(t, []time.Duration{0, 5*time.Second + tc.interval, 5270*time.Millisecond + 2*tc.interval}, startTimes)
			require.Equal(t, 3, b.copies)
			require.Contains(t, out.String(), "apply rewritten=2 skipped=0 failed=1 unprocessed=0")
		})
	}
}

func TestApplyCancellationDuringPacingLeavesRemainingObjectsUntouched(t *testing.T) {
	b := setupBucket(t, "1", "2")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	wait := func(ctx context.Context, interval time.Duration) error {
		cancel()
		return waitForRewrite(ctx, interval)
	}
	var out bytes.Buffer
	require.ErrorIs(t, b.run(ctx, applyArgs, &out, wait), context.Canceled)
	require.Equal(t, 1, b.copies)
	require.Equal(t, bucketObject{modified: testModified}, b.objects[testURN+"-2"])
	require.Contains(t, out.String(), "apply rewritten=1 skipped=0 failed=0 unprocessed=1")
}
