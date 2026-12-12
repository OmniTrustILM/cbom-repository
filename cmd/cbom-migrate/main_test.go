package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const migrationTestKey = "urn:uuid:7ec6498c-912e-4813-96d1-b01e70fbadaa-1"

type migrationTestObject struct {
	body    string
	meta    string
	tag     string
	time    time.Time
	omitTag bool
}

func (object migrationTestObject) writeTags(w io.Writer) {
	if object.omitTag {
		_, _ = io.WriteString(w, `<Tagging><TagSet></TagSet></Tagging>`)
		return
	}
	tag := object.tag
	if tag == "" {
		tag = "b"
	}
	_, _ = fmt.Fprintf(w, `<Tagging><TagSet><Tag><Key>a</Key><Value>%s</Value></Tag></TagSet></Tagging>`, tag)
}

type migrationTestServer struct {
	mu              sync.Mutex
	server          string
	objects         map[string]migrationTestObject
	version         string
	receiverVersion string
	onFirstReplica  func(*migrationTestObject)
	putCount        int
	override        func(http.ResponseWriter, *http.Request) bool
}

type migrationTestListEntry struct {
	Key          string
	LastModified string
	ETag         string
	Size         int
}

func (storage *migrationTestServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	storage.mu.Lock()
	defer storage.mu.Unlock()
	w.Header().Set("Server", storage.server)
	if storage.override != nil && storage.override(w, r) {
		return
	}
	if r.URL.Path == "/health" && storage.server == "RustFS" {
		_, _ = fmt.Fprintf(w, `{"service":"rustfs-endpoint","version":%q}`, storage.receiverVersion)
		return
	}
	if r.URL.Path == "/bucket" || r.URL.Path == "/bucket/" {
		storage.serveBucket(w, r)
		return
	}
	key, ok := strings.CutPrefix(r.URL.Path, "/bucket/")
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodPut {
		storage.put(w, r, key)
		return
	}
	object, exists := storage.objects[key]
	if !exists {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.URL.Query().Has("tagging") {
		object.writeTags(w)
		return
	}
	w.Header().Set("Content-Length", fmt.Sprint(len(object.body)))
	w.Header().Set("Content-Type", "application/vnd.cyclonedx+json")
	w.Header().Set("Last-Modified", object.time.UTC().Format(http.TimeFormat))
	w.Header().Set("ETag", `"object"`)
	if object.meta != "" {
		w.Header().Set("x-amz-meta-version", object.meta)
	}
	if r.Method == http.MethodGet && r.Header.Get("If-Match") == `"object"` {
		_, _ = io.WriteString(w, object.body)
	}
}

func (storage *migrationTestServer) serveBucket(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/xml")
	query := r.URL.Query()
	switch {
	case r.Method == http.MethodHead:
	case query.Has("versioning"):
		_, _ = fmt.Fprintf(w, "<VersioningConfiguration>%s</VersioningConfiguration>", storage.version)
	case query.Has("encryption"):
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<Error><Code>ServerSideEncryptionConfigurationNotFoundError</Code></Error>`)
	case query.Has("object-lock"):
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<Error><Code>ObjectLockConfigurationNotFoundError</Code></Error>`)
	case query.Get("list-type") == "2":
		var list []migrationTestListEntry
		for _, key := range slices.Sorted(maps.Keys(storage.objects)) {
			if !strings.HasPrefix(key, query.Get("prefix")) {
				continue
			}
			object := storage.objects[key]
			list = append(list, migrationTestListEntry{key, object.time.Format(time.RFC3339Nano), `"object"`, len(object.body)})
			if query.Get("max-keys") == "1" {
				break
			}
		}
		_ = xml.NewEncoder(w).Encode(struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []migrationTestListEntry
		}{Contents: list})
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func (storage *migrationTestServer) put(w http.ResponseWriter, r *http.Request, key string) {
	if _, exists := storage.objects[key]; storage.server != "RustFS" || exists || r.Header.Get("If-None-Match") != "*" ||
		r.Header.Get("x-minio-source-replication-request") != "true" || r.Header.Get("x-minio-source-version-id") != "null" ||
		r.Header.Get("x-amz-replication-status") != "REPLICA" || r.Header.Get("x-amz-tagging") != "a=b" ||
		!strings.Contains(r.Header.Get("Authorization"), "x-minio-source-mtime") {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	stamp, timeErr := time.Parse(time.RFC3339Nano, r.Header.Get("x-minio-source-mtime"))
	body, readErr := io.ReadAll(r.Body)
	if timeErr != nil || readErr != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if storage.objects == nil {
		storage.objects = make(map[string]migrationTestObject)
	}
	replica := migrationTestObject{body: string(body), meta: r.Header.Get("x-amz-meta-version"), time: stamp}
	if storage.putCount == 0 && storage.onFirstReplica != nil {
		storage.onFirstReplica(&replica)
	}
	storage.objects[key] = replica
	storage.putCount++
}

func migrationTestEnv(source, target string) map[string]string {
	return map[string]string{
		"SOURCE_S3_ENDPOINT": source, "SOURCE_S3_REGION": "us-east-1", "SOURCE_S3_BUCKET": "bucket",
		"SOURCE_S3_ACCESS_KEY": "source", "SOURCE_S3_SECRET_KEY": "source-key",
		"TARGET_S3_ENDPOINT": target, "TARGET_S3_REGION": "us-east-1", "TARGET_S3_BUCKET": "bucket",
		"TARGET_S3_ACCESS_KEY": "target", "TARGET_S3_SECRET_KEY": "target-key",
	}
}

func (storage *migrationTestServer) state(t *testing.T, wantPuts int, wantObjects map[string]migrationTestObject) {
	t.Helper()
	storage.mu.Lock()
	defer storage.mu.Unlock()
	require.Equal(t, wantPuts, storage.putCount)
	require.Equal(t, wantObjects, storage.objects)
}

func TestMigrationCopiesOnlyMissingObjectsAndVerifiesHistoricalTimes(t *testing.T) {
	stamp := time.Date(2025, time.February, 3, 4, 5, 6, 789000000, time.UTC)
	wantObject := migrationTestObject{body: `{"version":1}`, meta: "1", time: stamp}
	wantObjects := map[string]migrationTestObject{migrationTestKey: wantObject}
	source := &migrationTestServer{server: "MinIO", objects: maps.Clone(wantObjects)}
	target := &migrationTestServer{server: "RustFS"}
	sourceServer, targetServer := httptest.NewServer(source), httptest.NewServer(target)
	t.Cleanup(sourceServer.Close)
	t.Cleanup(targetServer.Close)
	env := migrationTestEnv(sourceServer.URL, targetServer.URL)
	getenv := func(key string) string { return env[key] }

	var output bytes.Buffer
	require.ErrorContains(t, run(context.Background(), nil, &output, getenv), "target is missing source objects")
	target.state(t, 0, nil)
	require.NoError(t, run(context.Background(), []string{"--apply"}, &output, getenv))
	first := output.String()
	require.Contains(t, first, `verified source_bucket="bucket" target_bucket="bucket" objects=1 copied=1 snapshot=`)
	target.state(t, 1, wantObjects)

	output.Reset()
	require.NoError(t, run(context.Background(), []string{"--apply"}, &output, getenv))
	require.Equal(t, strings.Replace(first, "copied=1", "copied=0", 1), output.String())
	target.state(t, 1, wantObjects)
	source.state(t, 0, wantObjects)

	changed := wantObject
	changed.time = stamp.Add(time.Millisecond)
	target.mu.Lock()
	target.objects[migrationTestKey] = changed
	target.mu.Unlock()
	require.ErrorContains(t, run(context.Background(), []string{"--apply"}, &output, getenv), "target object differs")
	target.state(t, 1, map[string]migrationTestObject{migrationTestKey: changed})

	source.mu.Lock()
	source.version = "<Status>Enabled</Status>"
	source.mu.Unlock()
	require.ErrorContains(t, run(context.Background(), []string{"--apply"}, &output, getenv), "requires an unversioned bucket")
	target.state(t, 1, map[string]migrationTestObject{migrationTestKey: changed})
}

func TestMigrationRejectsContentMetadataAndTagConflictsWithMatchingTimestamps(t *testing.T) {
	stamp := time.Date(2025, time.February, 3, 4, 5, 6, 789000000, time.UTC)
	good := migrationTestObject{body: `{"version":1}`, meta: "1", time: stamp}
	sourceObjects := map[string]migrationTestObject{
		migrationTestKey:       good,
		migrationTestKey + "0": {body: `{"version":10}`, meta: "10", time: stamp},
	}
	cases := []struct {
		name  string
		value migrationTestObject
		want  string
	}{
		{"same-length bytes", migrationTestObject{body: `{"version":2}`, meta: good.meta, time: stamp}, "target object differs in bytes"},
		{"user metadata", migrationTestObject{body: good.body, meta: "2", time: stamp}, "target object differs in metadata"},
		{"tags", migrationTestObject{body: good.body, meta: good.meta, tag: "c", time: stamp}, "target object differs in metadata"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Len(t, tc.value.body, len(good.body))
			targetObjects := map[string]migrationTestObject{migrationTestKey: tc.value}
			source := &migrationTestServer{server: "MinIO", objects: maps.Clone(sourceObjects)}
			target := &migrationTestServer{server: "RustFS", objects: maps.Clone(targetObjects)}
			sourceServer, targetServer := httptest.NewServer(source), httptest.NewServer(target)
			t.Cleanup(sourceServer.Close)
			t.Cleanup(targetServer.Close)
			env := migrationTestEnv(sourceServer.URL, targetServer.URL)
			getenv := func(key string) string { return env[key] }

			for _, args := range [][]string{nil, {"--apply"}} {
				var output bytes.Buffer
				err := run(context.Background(), args, &output, getenv)
				require.ErrorContains(t, err, tc.want, "args %v", args)
				require.Empty(t, output.String(), "args %v", args)
				target.state(t, 0, targetObjects)
				source.state(t, 0, sourceObjects)
			}
		})
	}
}

func TestMigrationChecksFirstReplicaRegardlessOfReportedVersion(t *testing.T) {
	cases := []struct {
		name         string
		version      string
		alreadyThere bool
		alter        func(*migrationTestObject)
		mismatch     string
	}{
		{name: "older version preserves timestamps", version: "1.0.6"},
		{name: "newer version preserves timestamps", version: "2.0.0", alreadyThere: true},
		{
			name: "receiver changes listing timestamp", version: "2.0.0",
			alter:    func(replica *migrationTestObject) { replica.time = replica.time.Add(time.Millisecond) },
			mismatch: "LIST or HEAD timestamp",
		},
		{
			name: "receiver drops a tag", version: "2.0.0",
			alter:    func(replica *migrationTestObject) { replica.omitTag = true },
			mismatch: "metadata",
		},
		{
			name: "receiver drops user metadata", version: "2.0.0",
			alter:    func(replica *migrationTestObject) { replica.meta = "" },
			mismatch: "metadata",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stamp := time.Date(2025, time.February, 3, 4, 5, 6, 789000000, time.UTC)
			first := migrationTestObject{body: `{"version":1}`, meta: "1", time: stamp}
			objects := map[string]migrationTestObject{
				migrationTestKey:       first,
				migrationTestKey + "0": {body: `{"version":10}`, meta: "10", time: stamp.Add(time.Millisecond)},
			}
			source := &migrationTestServer{server: "MinIO", objects: maps.Clone(objects)}
			target := &migrationTestServer{server: "RustFS", receiverVersion: tc.version, onFirstReplica: tc.alter}
			if tc.alreadyThere {
				target.objects = map[string]migrationTestObject{migrationTestKey: first}
			}
			sourceServer, targetServer := httptest.NewServer(source), httptest.NewServer(target)
			t.Cleanup(sourceServer.Close)
			t.Cleanup(targetServer.Close)
			env := migrationTestEnv(sourceServer.URL, targetServer.URL)
			var output bytes.Buffer
			err := run(context.Background(), []string{"--apply"}, &output, func(key string) string { return env[key] })
			if tc.alter != nil {
				require.ErrorContains(t, err, "first target replica failed verification: target object differs in "+tc.mismatch)
				require.ErrorContains(t, err, "object may remain in the target")
				require.NotContains(t, err.Error(), migrationTestKey)
				require.Empty(t, output.String())
				tc.alter(&first)
				target.state(t, 1, map[string]migrationTestObject{migrationTestKey: first})
			} else {
				require.NoError(t, err)
				wantPuts := len(objects)
				if tc.alreadyThere {
					wantPuts--
				}
				target.state(t, wantPuts, objects)
			}
			source.state(t, 0, objects)
		})
	}
}

func TestMigrationRejectsSourceInventoryChangeDuringCopy(t *testing.T) {
	stamp := time.Date(2025, time.February, 3, 4, 5, 6, 789000000, time.UTC)
	initial := map[string]migrationTestObject{
		migrationTestKey:       {body: `{"version":1}`, meta: "1", time: stamp},
		migrationTestKey + "0": {body: `{"version":10}`, meta: "10", time: stamp},
	}
	changed := maps.Clone(initial)
	addedKey := migrationTestKey + "1"
	changed[addedKey] = migrationTestObject{body: `{"version":11}`, meta: "11", time: stamp}
	source := &migrationTestServer{server: "MinIO", objects: maps.Clone(initial)}
	target := &migrationTestServer{server: "RustFS", onFirstReplica: func(*migrationTestObject) {
		source.mu.Lock()
		defer source.mu.Unlock()
		source.objects[addedKey] = changed[addedKey]
	}}
	sourceServer, targetServer := httptest.NewServer(source), httptest.NewServer(target)
	t.Cleanup(sourceServer.Close)
	t.Cleanup(targetServer.Close)
	env := migrationTestEnv(sourceServer.URL, targetServer.URL)
	var output bytes.Buffer
	err := run(context.Background(), []string{"--apply"}, &output, func(key string) string { return env[key] })
	require.ErrorContains(t, err, "source inventory changed during migration")
	require.Empty(t, output.String())
	source.state(t, 0, changed)
	target.state(t, len(initial), initial)
}

func TestMigrationRejectsInvalidSettingsBeforeConnecting(t *testing.T) {
	cases := []struct {
		name string
		args []string
		edit func(map[string]string)
		want string
	}{
		{name: "unexpected argument", args: []string{"extra"}, want: "unexpected positional arguments"},
		{name: "missing secret", edit: func(values map[string]string) { delete(values, "SOURCE_S3_SECRET_KEY") }, want: "SOURCE_S3_ENDPOINT"},
		{name: "embedded credentials", edit: func(values map[string]string) { values["TARGET_S3_ENDPOINT"] = "https://identity:secret@example.net" }, want: "must be a direct"},
		{name: "same endpoint", edit: func(values map[string]string) { values["TARGET_S3_ENDPOINT"] = "https://SOURCE.example.net/" }, want: "separate S3 endpoints"},
		{name: "same credentials", edit: func(values map[string]string) {
			values["TARGET_S3_ACCESS_KEY"], values["TARGET_S3_SECRET_KEY"] = values["SOURCE_S3_ACCESS_KEY"], values["SOURCE_S3_SECRET_KEY"]
		}, want: "separate S3 credentials"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := migrationTestEnv("https://source.example.net", "https://target.example.net")
			if tc.edit != nil {
				tc.edit(env)
			}
			err := run(context.Background(), tc.args, io.Discard, func(key string) string { return env[key] })
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), "source-key")
		})
	}
}

func TestMigrationStopsOnIncompleteOrUnqualifiedStorage(t *testing.T) {
	cases := []struct {
		name   string
		target bool
		match  func(*http.Request) bool
		status int
		body   string
		want   string
	}{
		{
			name: "bucket inaccessible", match: func(r *http.Request) bool { return r.Method == http.MethodHead },
			status: http.StatusForbidden, want: "cannot verify S3 bucket access",
		},
		{
			name: "unreadable versioning", match: func(r *http.Request) bool { return r.URL.Query().Has("versioning") },
			status: http.StatusForbidden, want: "cannot determine bucket versioning",
		},
		{
			name: "default encryption requested", target: true, match: func(r *http.Request) bool { return r.URL.Query().Has("encryption") },
			body: `<ServerSideEncryptionConfiguration><Rule><ApplyServerSideEncryptionByDefault><SSEAlgorithm>AES256</SSEAlgorithm></ApplyServerSideEncryptionByDefault></Rule></ServerSideEncryptionConfiguration>`,
			want: "without default encryption",
		},
		{
			name: "object lock enabled", target: true, match: func(r *http.Request) bool { return r.URL.Query().Has("object-lock") },
			body: `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`,
			want: "without Object Lock",
		},
		{
			name: "wrong target service", target: true, match: func(r *http.Request) bool { return r.URL.Path == "/health" },
			body: `{"service":"another-service","version":"1.0.7"}`, want: "target must identify itself as RustFS",
		},
		{
			name: "repeated continuation token", match: func(r *http.Request) bool { return r.URL.Query().Get("list-type") == "2" },
			body: `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>same</NextContinuationToken></ListBucketResult>`,
			want: "invalid continuation token",
		},
		{
			name: "unreadable source listing", match: func(r *http.Request) bool { return r.URL.Query().Get("list-type") == "2" },
			status: http.StatusForbidden, want: "cannot list objects",
		},
		{
			name: "unreadable source object", match: func(r *http.Request) bool { return r.Header.Get("If-Match") == `"object"` },
			status: http.StatusPreconditionFailed, want: "cannot read listed object bytes",
		},
		{
			name: "concurrent target PUT", target: true, match: func(r *http.Request) bool { return r.Method == http.MethodPut },
			status: http.StatusPreconditionFailed, want: "copy object 1 of 1: cannot create target replica",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			object := migrationTestObject{body: `{"version":1}`, meta: "1", time: time.Date(2025, time.February, 3, 4, 5, 6, 789000000, time.UTC)}
			wantObjects := map[string]migrationTestObject{migrationTestKey: object}
			source := &migrationTestServer{server: "MinIO", objects: maps.Clone(wantObjects)}
			target := &migrationTestServer{server: "RustFS"}
			server := source
			if tc.target {
				server = target
			}
			server.override = func(w http.ResponseWriter, r *http.Request) bool {
				if !tc.match(r) {
					return false
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				_, _ = io.WriteString(w, tc.body)
				return true
			}
			sourceServer, targetServer := httptest.NewServer(source), httptest.NewServer(target)
			t.Cleanup(sourceServer.Close)
			t.Cleanup(targetServer.Close)
			env := migrationTestEnv(sourceServer.URL, targetServer.URL)
			err := run(context.Background(), []string{"--apply"}, io.Discard, func(key string) string { return env[key] })
			require.ErrorContains(t, err, tc.want)
			source.state(t, 0, wantObjects)
			target.state(t, 0, nil)
		})
	}
}
