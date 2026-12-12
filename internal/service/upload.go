package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/OmniTrustILM/cbom-repository/internal/log"
	"github.com/OmniTrustILM/cbom-repository/internal/store"
	"github.com/OmniTrustILM/cbom-repository/internal/webhook"

	cdx "github.com/CycloneDX/cyclonedx-go"
	"github.com/google/uuid"
)

type BOMCreated struct {
	SerialNumber string      `json:"serialNumber"`
	Version      int         `json:"version"`
	CryptoStats  CryptoStats `json:"cryptoStats"`
}

// UploadBOM processes and stores a CycloneDX BOM (Bill of Materials) document.
// The function handles three distinct scenarios based on the BOM's serial number and version fields:
//
//  1. Missing serial number: Generates a new RFC-4122 compliant URN, sets version to 1,
//     and stores both the original BOM and a modified version with the generated fields.
//
//  2. Valid serial number with invalid version (< 1): If a BOM with this serial number already
//     exists, fetches existing versions for the serial number and assigns the next sequential
//     version number, otherwise assigns version 1. Stores the modified BOM with the updated
//     version field.
//
//  3. Valid serial number and version: Verifies the BOM doesn't already exist and stores
//     it as-is. Returns ErrAlreadyExists if a BOM with the same serial number and version
//     already exists.
//
// Cryptographic asset statistics are calculated for all uploaded BOMs and stored
// as metadata alongside the BOM document, together with the counting-algorithm
// version (CryptoStatsVersion) and, when the component walk stopped at its depth
// bound, the truncation marker that tells consumers the counts are a lower bound.
//
// Parameters:
//   - ctx: Context for cancellation, deadlines and additional slog fields.
//   - rc: Reader containing the BOM document (will be closed by this function)
//   - declaredVersion: CycloneDX version the caller explicitly declared (e.g. "1.6"
//     or "1.7"), or "" to auto-detect the version from the document's specVersion.
//
// Returns:
//   - BOMCreated: Contains the serial number, version, and crypto statistics of the stored BOM
//   - error: ErrValidation if validation fails, ErrAlreadyExists if the BOM already exists,
//     or other errors from decoding, encoding, or storage operations
func (s Service) UploadBOM(ctx context.Context, rc io.ReadCloser, declaredVersion string) (BOMCreated, error) {

	var buf bytes.Buffer
	tee := io.TeeReader(rc, &buf)
	defer func() {
		_ = rc.Close()
	}()

	ctx = log.ContextAttrs(ctx, slog.String("declared-bom-schema-version", declaredVersion))

	var bom cdx.BOM
	decoder := cdx.NewBOMDecoder(tee, cdx.BOMFileFormatJSON)
	if err := decoder.Decode(&bom); err != nil {
		slog.ErrorContext(ctx, "`cdx.Decode()` failed.", slog.String("error", err.Error()))
		// An oversized body surfaces here as *http.MaxBytesError; return it
		// unwrapped so the handler still classifies it 413 (via errors.As), not 400.
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return BOMCreated{}, err
		}
		// Transport/read failures (client disconnect, context cancel/deadline) are
		// not a problem with the client's BOM — surface them as 5xx, not 400.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return BOMCreated{}, fmt.Errorf("reading BOM body failed: %w", err)
		}
		// Otherwise the body is not decodable CycloneDX JSON: a client validation
		// error (400) with a stable message. The raw library error is kept only in
		// the slog line above, not coupled to the client-facing response.
		return BOMCreated{}, fmt.Errorf("%w: malformed CycloneDX JSON", ErrValidation)
	}

	// Cross-check the declared version only when the caller explicitly declared one
	// (via the Content-Type `version` parameter); when omitted, the version is
	// auto-detected from the document below, so there is nothing to cross-check.
	if err := uploadInputChecks(bom, declaredVersion); err != nil {
		return BOMCreated{}, fmt.Errorf("%w: %s", ErrValidation, err)
	}

	// Resolve the schema version to validate against: the explicitly declared
	// version, or — when none was declared — the document's own specVersion.
	effectiveVersion := declaredVersion
	if effectiveVersion == "" {
		// A document with no (or an unrecognized) specVersion decodes to the zero
		// value, whose String() is the raw "SpecVersion(0)". Reject it with a clean
		// message rather than leaking that stringer output to the client.
		if bom.SpecVersion < cdx.SpecVersion1_0 {
			return BOMCreated{}, fmt.Errorf("%w: missing or undetermined CycloneDX specVersion", ErrValidation)
		}
		effectiveVersion = bom.SpecVersion.String()
		ctx = log.ContextAttrs(ctx, slog.String("autodetected-bom-schema-version", effectiveVersion))
	}

	jsonSchema, ok := s.jsonSchemas[effectiveVersion]
	if !ok {
		// The (declared or auto-detected) version has no compiled schema — an
		// unsupported CycloneDX version. Treat as a validation error (400, not 500).
		slog.ErrorContext(ctx, "No schema validator for the CycloneDX version.", slog.String("version", effectiveVersion))
		return BOMCreated{}, fmt.Errorf("%w: unsupported CycloneDX version %q (supported: %v)", ErrValidation, effectiveVersion, s.SupportedVersion())
	}

	res := jsonSchema.Validate(buf.Bytes())
	if !res.IsValid() {
		return BOMCreated{}, fmt.Errorf("%w: does not conform to CycloneDX %s schema", ErrValidation, effectiveVersion)
	}

	cryptoStats, truncated := countCryptoStats(ctx, &bom)
	b, err := json.Marshal(cryptoStats)
	if err != nil {
		return BOMCreated{}, fmt.Errorf("`json.Marshal()` failed: %w", err)
	}
	stats := cryptoStatsMeta{statsJSON: string(b), truncated: truncated}

	var retVal BOMCreated
	var retErr error
	switch {
	case bom.SerialNumber == "":
		retVal, retErr = s.uploadCaseSNInvalid(ctx, bom, buf, stats)

	case bom.Version < 1:
		retVal, retErr = s.uploadCaseSNValidVersionInvalid(ctx, bom, stats)

	default:
		// serial number of the BOM is valid, version is set
		retVal, retErr = s.uploadCaseSNValidVersionValid(ctx, bom, buf, stats)
	}
	if retErr == nil {
		retVal.CryptoStats = cryptoStats
	}
	return retVal, retErr
}

// cryptoStatsMeta is what one upload knows about its own statistics: their JSON
// encoding and whether the component walk was cut short by maxComponentDepth. Every
// object an upload stores — the `original` copy and the normalised version alike —
// carries the same pair, so the two never disagree about the same document.
type cryptoStatsMeta struct {
	statsJSON string
	truncated bool
}

func (s Service) uploadCaseSNInvalid(ctx context.Context, bom cdx.BOM, orig bytes.Buffer, stats cryptoStatsMeta) (BOMCreated, error) {
	slog.DebugContext(ctx, "BOM does not have serial number specified - generating a new one.")
	bom.Version = 1
	metaOriginal := store.Metadata{
		Version:              "original",
		CryptoStats:          stats.statsJSON,
		CryptoStatsVersion:   CryptoStatsVersion,
		CryptoStatsTruncated: stats.truncated,
	}
	for {
		if err := ctx.Err(); err != nil {
			return BOMCreated{}, err
		}
		bom.SerialNumber = fmt.Sprintf("urn:uuid:%s", uuid.NewString())
		exists, err := s.store.KeyExists(ctx, uploadKey(bom.SerialNumber, bom.Version))
		if err != nil {
			return BOMCreated{}, err
		}
		if exists {
			continue
		}
		if _, err := s.store.Upload(ctx, uploadKeyOriginal(bom.SerialNumber), metaOriginal, orig.Bytes()); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				continue
			}
			return BOMCreated{}, err
		}
		break
	}
	ctx = log.ContextAttrs(ctx, slog.String("new-serial-number", bom.SerialNumber))
	slog.DebugContext(ctx, "Stored original BOM.")

	// store the modified BOM with serialNumber and version set
	var modifiedBuf bytes.Buffer
	encoder := cdx.NewBOMEncoder(&modifiedBuf, cdx.BOMFileFormatJSON)
	if err := encoder.Encode(&bom); err != nil {
		slog.ErrorContext(ctx, "`cdx.Encode()` failed.", slog.String("error", err.Error()))
		return BOMCreated{}, err
	}

	return s.storeNumberedBOM(ctx, bom, modifiedBuf.Bytes(), stats)
}

const maxVersionUploadAttempts = 4

func (s Service) uploadCaseSNValidVersionInvalid(ctx context.Context, bom cdx.BOM, stats cryptoStatsMeta) (BOMCreated, error) {
	var result BOMCreated
	var err error
	for range maxVersionUploadAttempts {
		result, err = s.uploadNextNumberedBOM(ctx, bom, stats)
		if !errors.Is(err, ErrAlreadyExists) {
			return result, err
		}
	}
	return result, err
}

func (s Service) uploadNextNumberedBOM(ctx context.Context, bom cdx.BOM, stats cryptoStatsMeta) (BOMCreated, error) {
	versions, hasOriginal, err := s.store.GetObjectVersions(ctx, bom.SerialNumber)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return BOMCreated{}, err
	}
	bom.Version = 1
	switch {
	case len(versions) > 0:
		bom.Version = versions[len(versions)-1] + 1
	case hasOriginal:
		// A generated upload may still be writing version 1 after its original copy.
		bom.Version = 2
	}
	slog.DebugContext(ctx, "Assigned BOM version.", slog.Int("version", bom.Version))

	var modifiedBuf bytes.Buffer
	encoder := cdx.NewBOMEncoder(&modifiedBuf, cdx.BOMFileFormatJSON)
	if err := encoder.Encode(&bom); err != nil {
		return BOMCreated{}, err
	}
	return s.storeNumberedBOM(ctx, bom, modifiedBuf.Bytes(), stats)
}

func (s Service) uploadCaseSNValidVersionValid(ctx context.Context, bom cdx.BOM, orig bytes.Buffer, stats cryptoStatsMeta) (BOMCreated, error) {
	slog.DebugContext(ctx, "BOM has serial number and version specified.")
	// let's make sure it doesn't exist already
	exists, err := s.store.KeyExists(ctx, uploadKey(bom.SerialNumber, bom.Version))
	if err != nil {
		return BOMCreated{}, err
	}
	if exists {
		return BOMCreated{
			SerialNumber: bom.SerialNumber,
			Version:      bom.Version,
		}, ErrAlreadyExists
	}

	return s.storeNumberedBOM(ctx, bom, orig.Bytes(), stats)
}

func (s Service) storeNumberedBOM(ctx context.Context, bom cdx.BOM, contents []byte, stats cryptoStatsMeta) (BOMCreated, error) {
	key := uploadKey(bom.SerialNumber, bom.Version)
	meta := store.Metadata{
		Version:              fmt.Sprintf("%d", bom.Version),
		CryptoStats:          stats.statsJSON,
		CryptoStatsVersion:   CryptoStatsVersion,
		CryptoStatsTruncated: stats.truncated,
	}
	result := BOMCreated{SerialNumber: bom.SerialNumber, Version: bom.Version}
	receipt, err := s.store.Upload(ctx, key, meta, contents)
	if errors.Is(err, store.ErrAlreadyExists) {
		return result, ErrAlreadyExists
	}
	if err != nil {
		return BOMCreated{}, err
	}
	if s.notifyUpload != nil {
		s.notifyUpload(webhook.Event{
			SerialNumber:      bom.SerialNumber,
			Version:           bom.Version,
			CreatedAt:         time.Now(),
			CryptoStats:       json.RawMessage(stats.statsJSON),
			S3Key:             key,
			ExpectedETag:      receipt.ETag,
			ExpectedVersionID: receipt.VersionID,
			MaxDocumentBytes:  int64(len(contents)),
		})
	}
	slog.DebugContext(ctx, "Stored numbered BOM.")
	return result, nil
}

// uploadInputChecks returns error in case BOM fails any of the input checks,
// nil otherwise.
func uploadInputChecks(bom cdx.BOM, declaredVersion string) error {
	if bom.BOMFormat != cdx.BOMFormat {
		return fmt.Errorf("required format %s", cdx.BOMFormat)
	}
	// if the serial number is set, it must be a valid URN conforming to RFC 4122
	if bom.SerialNumber != "" && !URNValid(bom.SerialNumber) {
		return fmt.Errorf("serial number not valid")
	}

	// When the caller explicitly declares a version, the document must match it.
	// When it is omitted (""), the version is auto-detected from the document, so
	// there is nothing to cross-check here.
	if declaredVersion != "" {
		cdxVersion, err := knownCdxVersion(declaredVersion)
		if err != nil {
			return err
		}
		if bom.SpecVersion != cdxVersion {
			return fmt.Errorf("required version %s", declaredVersion)
		}
	}

	return nil
}

func uploadKey(urn string, version int) string {
	return fmt.Sprintf("%s-%d", urn, version)
}

func uploadKeyOriginal(urn string) string {
	return fmt.Sprintf("%s-original", urn)
}

func knownCdxVersion(v string) (cdx.SpecVersion, error) {
	switch v {
	case "1.0":
		return cdx.SpecVersion1_0, nil
	case "1.1":
		return cdx.SpecVersion1_1, nil
	case "1.2":
		return cdx.SpecVersion1_2, nil
	case "1.3":
		return cdx.SpecVersion1_3, nil
	case "1.4":
		return cdx.SpecVersion1_4, nil
	case "1.5":
		return cdx.SpecVersion1_5, nil
	case "1.6":
		return cdx.SpecVersion1_6, nil
	case "1.7":
		return cdx.SpecVersion1_7, nil
	default:
		return -1, fmt.Errorf("unknown cyclonedx bom version %s", v)
	}
}
