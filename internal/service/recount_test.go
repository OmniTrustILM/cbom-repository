package service_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OmniTrustILM/cbom-repository/internal/service"
	"github.com/OmniTrustILM/cbom-repository/internal/store"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/require"
)

const (
	recountURN    = "urn:uuid:12345678-1234-1234-1234-123456789abc"
	recountNested = `{
	  "bomFormat":"CycloneDX","specVersion":"1.5",
	  "components":[{"type":"application","components":[
	    {"type":"cryptographic-asset","cryptoProperties":{"assetType":"algorithm"}},
	    {"type":"cryptographic-asset","cryptoProperties":{"assetType":"protocol"}}
	  ]}],"legacyField":"preserve bytes"
	}`
)

func TestRecountInventoryAndApply(t *testing.T) {
	ctx := t.Context()
	f := newFakeS3(2)
	old := time.Unix(1_750_000_000, 0)
	numbered, original, deep := recountURN+"-1", recountURN+"-original", recountURN+"-2"
	current, other, empty := recountURN+"-3", recountURN+"-4", recountURN+"-5"
	f.putRecount(numbered, old, recountNested, map[string]string{
		"version": "001", "crypto-stats": "invalid", "crypto-stats-truncated": "true", "custom": "keep me",
	})
	f.putRecount(original, old, recountNested, nil)
	f.putRecount(deep, old, `{"bomFormat":"CycloneDX","specVersion":"1.6","components":[`+
		strings.Repeat(`{"type":"application","components":[`, 1000)+
		`{"type":"cryptographic-asset","cryptoProperties":{"assetType":"algorithm"}}`+
		strings.Repeat(`]}`, 1000)+`]}`, map[string]string{"version": "2"})
	f.putRecount(current, old, recountNested, map[string]string{"crypto-stats-version": "2"})
	f.putRecount(other, old, recountNested, map[string]string{"crypto-stats-version": "8"})
	f.putRecount(empty, old, recountNested, map[string]string{"crypto-stats-version": ""})
	f.putRecount("unrelated-7", old, recountNested, nil)
	f.putRecount("urn:uuid:not-a-uuid-1", old, recountNested, nil)
	obj := f.objects[current]
	obj.headers.MissingMeta = aws.Int32(1)
	f.objects[current] = obj

	obj = f.objects[numbered]
	obj.headers.CacheControl = aws.String("private, max-age=60")
	obj.headers.ContentDisposition = aws.String("attachment; filename=cbom.json")
	obj.headers.ContentEncoding = aws.String("identity")
	obj.headers.ContentLanguage = aws.String("en")
	obj.headers.ContentType = aws.String("application/vnd.cyclonedx+json")
	obj.headers.ExpiresString = aws.String(old.Add(24 * time.Hour).UTC().Format(http.TimeFormat))
	obj.headers.WebsiteRedirectLocation = aws.String("/view")
	obj.headers.StorageClass = types.StorageClassStandardIa
	obj.headers.ServerSideEncryption = types.ServerSideEncryptionAes256
	obj.tags = map[string]string{"purpose": "retention"}
	f.objects[numbered] = obj

	recount := service.NewRecount(store.NewRecount("bucket", f))
	inventory, err := recount.Inventory(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{numbered, deep, original}, inventory.Candidates)
	require.Equal(t, 1, inventory.Current)
	require.Equal(t, 2, inventory.Other)
	require.Equal(t, 2, inventory.Skipped)
	require.Equal(t, 4, f.listCalls)
	require.Zero(t, f.recountGets)
	require.Empty(t, f.recountCopies)

	result, err := recount.Apply(ctx, inventory, store.RecountAWS, nil)
	require.NoError(t, err)
	require.Equal(t, service.RecountResult{Rewritten: 3}, result)
	require.Len(t, f.objects, 8)
	require.Equal(t, []string{numbered, deep, original}, f.recountCopies)
	require.Equal(t, recountNested, f.objects[numbered].body)
	require.Equal(t, recountNested, f.objects[original].body)
	require.Equal(t, obj.headers, f.objects[numbered].headers)
	require.Equal(t, obj.tags, f.objects[numbered].tags)
	require.Equal(t, map[string]string{
		"version": "001", "custom": "keep me", "crypto-stats-version": "2",
		"crypto-stats": `{"cryptoAssets":{"total":2,"algorithms":{"total":1},"certificates":{"total":0},"protocols":{"total":1},"relatedCryptoMaterials":{"total":0}}}`,
	}, f.objects[numbered].metadata)
	require.NotContains(t, f.objects[original].metadata, "version")
	require.Equal(t, "true", f.objects[deep].metadata["crypto-stats-truncated"])
	for _, key := range []string{numbered, deep, original} {
		require.True(t, f.objects[key].lastModified.After(old), key)
	}
	for _, key := range []string{current, other, empty, "unrelated-7", "urn:uuid:not-a-uuid-1"} {
		require.Equal(t, old, f.objects[key].lastModified, key)
	}

	entries, err := searchEntries(newSvc(t, f), old.Unix(), 10)
	require.NoError(t, err)
	require.Equal(t, map[string]int{numbered: 1, deep: 1, original: 1}, idSet(entries))
	for _, entry := range entries {
		if entryID(entry) == numbered {
			require.Equal(t, 2, entry.CryptoStats.CryptoAsset.Total)
		}
	}
	again, err := recount.Inventory(ctx)
	require.NoError(t, err)
	require.Empty(t, again.Candidates)
}

func TestRecountReportsUnsupportedAndMalformedObjectsAsFailed(t *testing.T) {
	f := newFakeS3(2)
	old := time.Unix(1_750_000_000, 0)
	malformed, foreign, trailing, protected, incomplete, huge := recountURN+"-1", recountURN+"-2", recountURN+"-3", recountURN+"-4", recountURN+"-5", recountURN+"-6"
	invalidExpires, noncanonicalExpires, replicated := recountURN+"-7", recountURN+"-8", recountURN+"-9"
	f.putRecount(malformed, old, `{"bomFormat":"CycloneDX",`, nil)
	f.putRecount(foreign, old, `{"bomFormat":"SPDX","specVersion":"1.5"}`, nil)
	f.putRecount(trailing, old, recountNested+`{}`, nil)
	f.putRecount(protected, old, recountNested, nil)
	f.putRecount(incomplete, old, recountNested, nil)
	f.putRecount(huge, old, recountNested, nil)
	f.putRecount(invalidExpires, old, recountNested, nil)
	f.putRecount(noncanonicalExpires, old, recountNested, nil)
	f.putRecount(replicated, old, recountNested, nil)
	for key, fn := range map[string]func(*s3.HeadObjectOutput){
		protected:           func(h *s3.HeadObjectOutput) { h.ObjectLockLegalHoldStatus = types.ObjectLockLegalHoldStatusOn },
		incomplete:          func(h *s3.HeadObjectOutput) { h.MissingMeta = aws.Int32(1) },
		huge:                func(h *s3.HeadObjectOutput) { h.ContentLength = aws.Int64(5_368_709_121) },
		invalidExpires:      func(h *s3.HeadObjectOutput) { h.ExpiresString = aws.String("invalid date") },
		noncanonicalExpires: func(h *s3.HeadObjectOutput) { h.ExpiresString = aws.String("Tue, 29 Apr 2014 18:30:38.1 GMT") },
		replicated:          func(h *s3.HeadObjectOutput) { h.ReplicationStatus = types.ReplicationStatusReplica },
	} {
		obj := f.objects[key]
		fn(&obj.headers)
		f.objects[key] = obj
	}
	recount := service.NewRecount(store.NewRecount("bucket", f))
	inventory, err := recount.Inventory(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{malformed, foreign, trailing, protected, incomplete, huge, invalidExpires, noncanonicalExpires, replicated}, inventory.Candidates)
	require.Zero(t, inventory.Skipped)
	result, err := recount.Apply(t.Context(), inventory, store.RecountAWS, nil)
	require.EqualError(t, err, "recount failed for 9 objects")
	require.Equal(t, service.RecountResult{Failed: 9}, result)
	require.Equal(t, 3, f.recountGets)
	require.Empty(t, f.recountCopies)
	for key, obj := range f.objects {
		require.Equal(t, old, obj.lastModified, key)
		require.Empty(t, obj.metadata, key)
	}
}

func TestRecountLimitsLegacyBOMBytes(t *testing.T) {
	const defaultLimit = 20 * 1024 * 1024
	for _, tc := range []struct {
		name       string
		bodyLength int
		headLength int64
		wantGets   int
		want       service.RecountResult
	}{
		{"oversized head", len(recountNested), defaultLimit + 1, 0, service.RecountResult{Failed: 1}},
		{"oversized body", defaultLimit + 1, defaultLimit, 1, service.RecountResult{Failed: 1}},
		{"exact limit", defaultLimit, defaultLimit, 1, service.RecountResult{Rewritten: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeS3(2)
			old := time.Unix(1_750_000_000, 0)
			key := recountURN + "-1"
			body := recountNested + strings.Repeat(" ", tc.bodyLength-len(recountNested))
			f.putRecount(key, old, body, nil)
			obj := f.objects[key]
			obj.headers.ContentLength = aws.Int64(tc.headLength)
			f.objects[key] = obj

			recount := service.NewRecount(store.NewRecount("bucket", f))
			inventory, err := recount.Inventory(t.Context())
			require.NoError(t, err)
			require.Equal(t, []string{key}, inventory.Candidates)
			require.Zero(t, f.recountGets)

			result, err := recount.Apply(t.Context(), inventory, store.RecountAWS, nil)
			if tc.want.Failed != 0 {
				require.Error(t, err)
				require.Equal(t, old, f.objects[key].lastModified)
				require.Empty(t, f.objects[key].metadata)
			} else {
				require.NoError(t, err)
				require.Equal(t, "2", f.objects[key].metadata["crypto-stats-version"])
			}
			require.Equal(t, tc.want, result)
			require.Equal(t, tc.wantGets, f.recountGets)
			require.Len(t, f.recountCopies, tc.want.Rewritten)
		})
	}
}

func TestRecountRechecksIdentityAfterPacing(t *testing.T) {
	f := newFakeS3(2)
	old := time.Unix(1_750_000_000, 0)
	key := recountURN + "-1"
	f.putRecount(key, old, recountNested, map[string]string{"custom": "legacy"})
	recount := service.NewRecount(store.NewRecount("bucket", f))
	inventory, err := recount.Inventory(t.Context())
	require.NoError(t, err)

	result, err := recount.Apply(t.Context(), inventory, store.RecountAWS, func(context.Context) error {
		// Metadata may change with the same ETag and before the HEAD timestamp advances.
		f.putRecount(key, old, recountNested, map[string]string{"custom": "updated"})
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, service.RecountResult{Skipped: 1}, result)
	require.Empty(t, f.recountCopies)
	require.Equal(t, map[string]string{"custom": "updated"}, f.objects[key].metadata)
}

func TestRecountResolvesAmbiguousAndLeavesFailedCopyForRerun(t *testing.T) {
	f := newFakeS3(2)
	old := time.Unix(1_750_000_000, 0)
	first, second := recountURN+"-1", recountURN+"-2"
	f.putRecount(first, old, recountNested, nil)
	f.putRecount(second, old, recountNested, nil)
	f.recountCopyFault = func(key string) (bool, error) {
		return key == first, errors.New("connection dropped")
	}
	recount := service.NewRecount(store.NewRecount("bucket", f))
	inventory, err := recount.Inventory(t.Context())
	require.NoError(t, err)
	result, err := recount.Apply(t.Context(), inventory, store.RecountAWS, nil)
	require.Error(t, err)
	require.Equal(t, service.RecountResult{Rewritten: 1, Failed: 1}, result)
	require.Equal(t, []string{first, second}, f.recountCopies)
	firstTime := f.objects[first].lastModified
	require.True(t, firstTime.After(old))
	require.Equal(t, old, f.objects[second].lastModified)

	f.recountCopyFault = nil
	again, err := recount.Inventory(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{second}, again.Candidates)
	result, err = recount.Apply(t.Context(), again, store.RecountAWS, nil)
	require.NoError(t, err)
	require.Equal(t, service.RecountResult{Rewritten: 1}, result)
	require.Equal(t, []string{first, second, second}, f.recountCopies)
	require.Equal(t, firstTime, f.objects[first].lastModified)
}

func TestRecountCancellationLeavesRemainingCandidatesUntouched(t *testing.T) {
	f := newFakeS3(2)
	old := time.Unix(1_750_000_000, 0)
	first, second := recountURN+"-1", recountURN+"-2"
	f.putRecount(first, old, recountNested, nil)
	f.putRecount(second, old, recountNested, nil)
	recount := service.NewRecount(store.NewRecount("bucket", f))
	inventory, err := recount.Inventory(t.Context())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	hooks := 0
	result, err := recount.Apply(ctx, inventory, store.RecountAWS, func(ctx context.Context) error {
		hooks++
		if hooks == 2 {
			cancel()
		}
		return ctx.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, service.RecountResult{Rewritten: 1, Unprocessed: 1}, result)
	require.Equal(t, []string{first}, f.recountCopies)
	require.Equal(t, old, f.objects[second].lastModified)
}

func TestRecountProfileAndIncompleteInventoryBlockWrites(t *testing.T) {
	f := newFakeS3(1)
	key := recountURN + "-1"
	f.putRecount(key, time.Unix(1_750_000_000, 0), recountNested, nil)
	recount := service.NewRecount(store.NewRecount("bucket", f))
	inventory, err := recount.Inventory(t.Context())
	require.NoError(t, err)

	_, err = recount.Apply(t.Context(), inventory, store.RecountProfile("unknown"), nil)
	require.Error(t, err)
	f.recountOwnership = types.ObjectOwnershipBucketOwnerPreferred
	_, err = recount.Apply(t.Context(), inventory, store.RecountAWS, nil)
	require.Error(t, err)

	f.recountOwnership = types.ObjectOwnershipBucketOwnerEnforced
	f.headErr[key] = errors.New("access denied")
	partial, err := recount.Inventory(t.Context())
	require.Error(t, err)
	_, err = recount.Apply(t.Context(), partial, store.RecountAWS, nil)
	require.Error(t, err)
	require.Empty(t, f.recountCopies)
}

func TestRecountConfirmsAmbiguousMultipartCopyByDigest(t *testing.T) {
	for _, tc := range []struct {
		name      string
		alterBody bool
		want      service.RecountResult
	}{
		{name: "identical bytes", want: service.RecountResult{Rewritten: 1}},
		{name: "different bytes", alterBody: true, want: service.RecountResult{Failed: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeS3(2)
			key := recountURN + "-1"
			f.putRecount(key, time.Unix(1_750_000_000, 0), recountNested, nil)
			obj := f.objects[key]
			obj.etag = `"9739b90a0fa7ea6d9f96f077becffaf7-2"`
			f.objects[key] = obj
			f.recountCopyFault = func(string) (bool, error) {
				return true, errors.New("connection dropped")
			}
			f.recountAfterCopy = func(obj fakeObject) fakeObject {
				obj.etag = `"9739b90a0fa7ea6d9f96f077becffaf7"`
				if tc.alterBody {
					obj.body = strings.Replace(obj.body, "preserve bytes", "modified bytes", 1)
				}
				return obj
			}
			recount := service.NewRecount(store.NewRecount("bucket", f))
			inventory, err := recount.Inventory(t.Context())
			require.NoError(t, err)
			result, err := recount.Apply(t.Context(), inventory, store.RecountAWS, nil)
			if tc.alterBody {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, result)
			require.Equal(t, []string{key}, f.recountCopies)
			require.Equal(t, 2, f.recountGets)
		})
	}
}

func TestRecountMinIOUsesCurrentSourceGuard(t *testing.T) {
	f := newFakeS3(1)
	key := recountURN + "-original"
	f.putRecount(key, time.Unix(1_750_000_000, 0), recountNested, nil)
	obj := f.objects[key]
	obj.headers.ServerSideEncryption = ""
	f.objects[key] = obj
	recount := service.NewRecount(store.NewRecount("bucket", f))
	inventory, err := recount.Inventory(t.Context())
	require.NoError(t, err)
	result, err := recount.Apply(t.Context(), inventory, store.RecountMinIO, nil)
	require.NoError(t, err)
	require.Equal(t, service.RecountResult{Rewritten: 1}, result)
	require.Equal(t, []string{key}, f.recountCopies)
}

type brokenRecountPager struct {
	*fakeS3
}

func (f brokenRecountPager) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	out, err := f.fakeS3.ListObjectsV2(ctx, in, opts...)
	if err == nil {
		out.IsTruncated = aws.Bool(true)
	}
	return out, err
}

func TestRecountRejectsTruncatedListingWithoutContinuation(t *testing.T) {
	f := newFakeS3(1)
	key := recountURN + "-original"
	f.putRecount(key, time.Unix(1_750_000_000, 0), recountNested, nil)
	recount := service.NewRecount(store.NewRecount("bucket", brokenRecountPager{f}))
	inventory, err := recount.Inventory(t.Context())
	require.Error(t, err)
	require.Equal(t, []string{key}, inventory.Candidates)
	result, err := recount.Apply(t.Context(), inventory, store.RecountAWS, nil)
	require.Error(t, err)
	require.Equal(t, service.RecountResult{Unprocessed: 1}, result)
	require.Empty(t, f.recountCopies)
}
