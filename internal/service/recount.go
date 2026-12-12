package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"

	cdx "github.com/CycloneDX/cyclonedx-go"
	"github.com/OmniTrustILM/cbom-repository/internal/store"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const DefaultRecountMaxBOMBytes int64 = 20 * 1024 * 1024

// Recount manages the inventory and apply passes for legacy statistics.
type Recount struct {
	storage *store.RecountStore
}

func NewRecount(storage store.RecountStore) Recount {
	return Recount{storage: &storage}
}

// RecountInventory is the read-only classification of current bucket objects.
type RecountInventory struct {
	Candidates []string
	Current    int
	Other      int
	Skipped    int

	source    *store.RecountStore
	snapshots map[string]*s3.HeadObjectOutput
}

// RecountResult classifies attempted and outstanding work from one apply.
type RecountResult struct {
	Rewritten   int
	Skipped     int
	Failed      int
	Unprocessed int
}

func (r Recount) Inventory(ctx context.Context) (RecountInventory, error) {
	out := RecountInventory{snapshots: make(map[string]*s3.HeadObjectOutput)}
	err := r.storage.Walk(ctx, func(key string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		urn, version, ok := splitObjectKey(key)
		if !ok || !URNValid(urn) || !ValidVersion(version) {
			out.Skipped++
			return nil
		}

		head, err := r.storage.Inspect(ctx, key)
		if errors.Is(err, store.ErrNotFound) {
			out.Skipped++
			return nil
		}
		if err != nil {
			return fmt.Errorf("inventory %s: %w", key, err)
		}
		marker, hasMarker := store.RecountMarker(head.Metadata)
		switch {
		case hasMarker && marker == CryptoStatsVersion:
			out.Current++
		case hasMarker:
			out.Other++
		case aws.ToInt32(head.MissingMeta) != 0:
			out.Skipped++
		default:
			out.Candidates = append(out.Candidates, key)
			out.snapshots[key] = head
		}
		return nil
	})
	if err == nil {
		out.source = r.storage
	}
	return out, err
}

// RecountApplyOptions configures the storage profile, body size limit and copy pacing.
type RecountApplyOptions struct {
	Profile     store.RecountProfile
	MaxBOMBytes int64
	BeforeCopy  func(context.Context) error
}

// Apply processes a complete inventory serially with the default body size limit.
func (r Recount) Apply(
	ctx context.Context,
	inventory RecountInventory,
	profile store.RecountProfile,
	beforeCopy func(context.Context) error,
) (RecountResult, error) {
	return r.ApplyWithOptions(ctx, inventory, RecountApplyOptions{
		Profile: profile, MaxBOMBytes: DefaultRecountMaxBOMBytes, BeforeCopy: beforeCopy,
	})
}

// ApplyWithOptions runs BeforeCopy after validating each candidate and before the
// final metadata check. A nil hook applies no delay.
func (r Recount) ApplyWithOptions(ctx context.Context, inventory RecountInventory, options RecountApplyOptions) (RecountResult, error) {
	result := RecountResult{Unprocessed: len(inventory.Candidates)}
	if options.MaxBOMBytes <= 0 {
		return result, errors.New("recount body size limit must be positive")
	}
	if inventory.source == nil || inventory.source != r.storage {
		return result, errors.New("apply requires a complete inventory of this bucket")
	}
	writer, err := r.storage.PrepareApply(ctx, options.Profile)
	if err != nil {
		return result, err
	}
	for _, key := range inventory.Candidates {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		err := r.applyCandidate(ctx, writer, key, inventory.snapshots[key], options)
		switch {
		case err == nil:
			result.Rewritten++
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return result, err
		case errors.Is(err, store.ErrRecountChanged):
			result.Skipped++
			slog.InfoContext(ctx, "Recount candidate skipped", "key", key, "reason", err.Error())
		default:
			result.Failed++
			slog.WarnContext(ctx, "Recount candidate failed", "key", key, "reason", err.Error())
		}
		result.Unprocessed--
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if result.Failed != 0 {
		return result, fmt.Errorf("recount failed for %d objects", result.Failed)
	}
	return result, nil
}

func (r Recount) applyCandidate(
	ctx context.Context,
	writer store.RecountWriter,
	key string,
	expected *s3.HeadObjectOutput,
	options RecountApplyOptions,
) error {
	if expected == nil {
		return store.ErrRecountChanged
	}
	head, err := r.storage.Inspect(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		return store.ErrRecountChanged
	}
	if err != nil {
		return err
	}
	if !store.SameRecountObject(expected, head) {
		return store.ErrRecountChanged
	}
	if reason := writer.UnsupportedReason(head); reason != "" {
		return errors.New(reason)
	}
	if *head.ContentLength > options.MaxBOMBytes {
		return recountBodyLimitError(options.MaxBOMBytes)
	}

	body, err := r.storage.Read(ctx, key, head)
	if err != nil {
		return err
	}
	stats, digest, err := recountBody(ctx, body, options.MaxBOMBytes)
	if err != nil {
		return err
	}
	if options.BeforeCopy != nil {
		if err := options.BeforeCopy(ctx); err != nil {
			return err
		}
	}
	return writer.Rewrite(ctx, key, head, stats.statsJSON, CryptoStatsVersion, stats.truncated, digest)
}

// The upload diagnostics include identifiers drawn from the document.
var recountStatsLogger = slog.New(slog.DiscardHandler)

func recountBody(ctx context.Context, body io.ReadCloser, maxBOMBytes int64) (cryptoStatsMeta, [sha256.Size]byte, error) {
	defer func() { _ = body.Close() }()
	hasher := sha256.New()
	limited := &io.LimitedReader{R: body, N: maxBOMBytes}
	decoder := json.NewDecoder(io.TeeReader(limited, hasher))
	var bom cdx.BOM
	err := decoder.Decode(&bom)
	valid := err == nil && bom.BOMFormat == cdx.BOMFormat && bom.SpecVersion >= cdx.SpecVersion1_0
	if valid {
		_, err = decoder.Token()
		valid = err == io.EOF
	}
	if limited.N == 0 {
		// Probe for one extra byte so a body exactly at the limit is still accepted.
		if n, err := io.CopyN(io.Discard, body, 1); n != 0 {
			return cryptoStatsMeta{}, [sha256.Size]byte{}, recountBodyLimitError(maxBOMBytes)
		} else if err != io.EOF {
			return cryptoStatsMeta{}, [sha256.Size]byte{}, recountBodyError(ctx)
		}
	}
	if !valid {
		return cryptoStatsMeta{}, [sha256.Size]byte{}, recountBodyError(ctx)
	}
	stats, truncated := countCryptoStatsWithLogger(ctx, &bom, recountStatsLogger)
	data, err := json.Marshal(stats)
	if err != nil {
		return cryptoStatsMeta{}, [sha256.Size]byte{}, errors.New("cannot encode recounted statistics")
	}
	return cryptoStatsMeta{statsJSON: string(data), truncated: truncated}, [sha256.Size]byte(hasher.Sum(nil)), nil
}

func recountBodyLimitError(maxBOMBytes int64) error {
	return fmt.Errorf("object body exceeds the %d-byte recount limit (--max-bom-bytes)", maxBOMBytes)
}

func recountBodyError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New("object body is not readable CycloneDX JSON")
}
