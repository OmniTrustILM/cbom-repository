---
sidebar_position: 5
---

# API usage

The examples use the default HTTP prefix `/api`. If you change `APP_HTTP_PREFIX` or route requests through a proxy, set the API base URL to the prefix your client can reach. For paths starting at `/v1` and the request and response schemas, see the [OpenAPI specification](https://github.com/OmniTrustILM/cbom-repository/blob/main/api/openapi.yaml).

| Method | Path with default prefix | Operation |
| --- | --- | --- |
| POST | `/api/v1/bom` | [Upload a BOM](#upload-a-bom) |
| GET | `/api/v1/bom` | [Search for BOMs](#search-for-boms) |
| GET | `/api/v1/bom/{urn}` | [Retrieve a BOM](#retrieve-a-bom) |
| GET | `/api/v1/bom/{urn}/versions` | List stored versions and their statistics |
| GET | `/api/v1/health` | [Get overall health and component details](#health-endpoints) |
| GET | `/api/v1/health/liveness` | Probe the running process |
| GET | `/api/v1/health/readiness` | Check whether the service is ready to accept traffic |

Set the base URL for the commands below. For a first upload from a fresh instance, follow the [quickstart](quickstart.md).

```bash
api_base=http://localhost:8080/api
```

## Upload a BOM

Send a CycloneDX 1.6 or 1.7 JSON document with the `application/vnd.cyclonedx+json` content type.

```bash
curl -fsS "$api_base/v1/bom" \
  -H 'Content-Type: application/vnd.cyclonedx+json' \
  --data-binary @cbom.json
```

The repository validates the document against the schema selected by its `specVersion`. If you include a media-type parameter such as `Content-Type: application/vnd.cyclonedx+json; version=1.7`, the document's `specVersion` must match. These values identify the **CycloneDX schema version**. The integer `version` in the document identifies a **revision of that BOM**.

| Fields in the uploaded document | Stored result |
| --- | --- |
| Valid `serialNumber` and positive integer `version` | Stores the submitted document as that revision. If the revision already exists, the request returns `409 Conflict`. |
| Valid `serialNumber`, omitted `version` | Assigns the next revision after the highest existing numbered revision, or `1` for a new serial number. Stores the document with the assigned version. |
| Omitted `serialNumber` | Generates a UUID URN and stores two copies under it. The `original` copy preserves the submitted document, and the normalized copy receives the generated serial number and version `1`, even if the submitted document specified a different version. |

When providing a serial number, use the lowercase UUID URN form `urn:uuid:3e671687-395b-41f5-a30f-a58921a69b79`. An explicit version of zero fails schema validation. To preserve signed bytes, retrieve `original` after an upload without a serial number, or supply both a valid serial number and version to have the submitted bytes stored as that revision. Uploads that generate a serial number or assign a revision can create a new stored revision when repeated.

A successful upload returns `201 Created` and a JSON object with `serialNumber`, the assigned integer `version`, and `cryptoStats`. The statistics count `cryptographic-asset` components by `cryptoProperties.assetType` within the top-level `components` tree, including nested components through depth 1000. Components under `metadata`, `formulation`, and `services` are outside that count.

## Retrieve a BOM

Use the `serialNumber` returned by the upload or search. Set `urn` to that value before running these commands.

```bash
curl -fsS "$api_base/v1/bom/$urn" -o cbom-latest.json
curl -fsS "$api_base/v1/bom/$urn?version=1" -o cbom-v1.json
curl -fsS "$api_base/v1/bom/$urn/versions"
```

The first request fetches the highest numbered revision. To select a revision, pass a positive decimal integer without leading zeros, or use `?version=original` when an original copy exists. An empty or whitespace-only `version` selects the latest revision. The download returns the stored CycloneDX JSON with content type `application/vnd.cyclonedx+json`.

The `/versions` request returns a JSON array with a string `version`, `created_at`, and `cryptoStats` for each listed revision. It includes `original` when present. Objects with missing statistics metadata are omitted, and unreadable statistics cause the request to fail. A known revision can still be fetched directly by its version when its statistics metadata is missing or unreadable.

## Search for BOMs

Search returns a JSON array with one entry per matching stored revision, including `original` when present. An entry has a `serialNumber`, a string `version`, an RFC 3339 `created_at` timestamp at whole-second precision, and `cryptoStats`. The repository filters matches using the last-modified time from the object listing. A BOM's CycloneDX metadata timestamp is independent of when the repository stored it.

### Walk the results

1. Start a run with `after` set to a non-negative Unix timestamp in seconds and `limit` set to an integer from 1 to 1000. Use `after=0` for an initial inventory.

   ```bash
   curl -fsS -D - "$api_base/v1/bom?after=0&limit=100"
   ```

2. Process the page. If the response includes `Link` with `rel="next"`, resolve the target against the URL used for that request. For example, a target of the form `bom?cursor=...&limit=100` keeps the public path prefix when resolved against `https://repository.example.net/api/v1/bom?after=0&limit=100`. If your proxy rewrites the final path segment, apply the link's query string to your configured search URL.
3. Request the next page using its `cursor` and `limit` and leave out `after`. Pass the opaque cursor verbatim. Keep following `rel="next"` until it is absent. A full page can be the last one, and a link can lead to an empty final page.

The initial page includes entries strictly after `after` at whole-second precision. If it reaches `limit`, it also includes any remaining entries from that last second, so it can exceed the requested size. Cursor pages contain at most `limit` entries. Both paged modes order entries by the listing timestamp at millisecond precision, using the object key to break ties, and derive `created_at` from that listing timestamp.

The listing skips keys that lack a version separator or have an invalid version suffix, and objects that disappear before their metadata is fetched. Each request lists the bucket, then fetches object metadata for the page's candidates. Paging reduces the amount of metadata processed per request while the bucket listing cost remains.

The repository exposes the `Link` header to allowed origins. For browser clients running on another origin, see the [CORS configuration](configuration.md).

### Run an incremental import

Record the time the run starts. After the last page is processed successfully, save the start time in Unix seconds minus an overlap as the next run's `after` watermark. Use an overlap that covers clock skew, the longest expected upload duration, and one additional second for timestamp precision. The overlap covers uploads that become visible during the run, including multipart uploads whose timestamps can precede their completion.

Expect duplicates across runs and deduplicate by `(serialNumber, version)`. If any request or page processing fails, restart from the previous successful watermark. Cursor tokens belong to the current run. Persist the timestamp watermark for future runs.

### Statistics warnings and unpaged search

Paged search includes entries with absent or unreadable statistics and reports a warning. A document returned with a statistics warning can still be retrieved by its URN and version.

| Warning | Meaning |
| --- | --- |
| `crypto-stats-missing` | The object lacks statistics metadata. `cryptoStats` is `null`. |
| `crypto-stats-invalid` | The statistics metadata could not be decoded. `cryptoStats` is `null`. |
| `crypto-stats-shallow` | Legacy counts cover only the top-level `components` array. |
| `crypto-stats-truncated` | Counts stop at the service's 1000-level depth bound. |

For storage diagnostics, inspect the object's S3 user metadata. Uploads record the stored `version` and the counts in `crypto-stats`. New uploads set `crypto-stats-version` to `2` for the nested count. Older objects may lack that field. If the count stops at the depth bound, the upload also sets `crypto-stats-truncated` to `true`.

With `after` alone, the legacy unpaged request returns all matching entries in object-store listing order and compares timestamps at the precision provided by the object store. It derives `created_at` from the last-modified time returned by S3 `HeadObject`, falling back to the listing timestamp if that header is missing. It skips entries with missing statistics metadata and fails on unreadable statistics. It omits both `warnings` and the `Link` header.

Existing clients that repeatedly request pages using `after` and `limit` can still advance `after` to the last entry's `created_at` within the run. The initial-page rule keeps all results from the boundary second together. Use the run-start watermark between runs.

## Health endpoints

All three health routes return `application/json` with `status` and `components`.

| Route under the API base URL | Behavior |
| --- | --- |
| `/v1/health` | Reports overall status and component details. A failed storage check can return `200 OK` with overall status `DEGRADED` and `components.storage.status` set to `DOWN`. |
| `/v1/health/liveness` | Returns `200 OK` with status `UP` when the running process can answer. |
| `/v1/health/readiness` | Checks access to the configured bucket with S3 `HeadBucket`. It returns `200 OK` with status `UP` or `503 Service Unavailable` with status `OUT_OF_SERVICE` when storage is unavailable. |

Use readiness for traffic routing and the overall health response to inspect storage status. For storage and probe failures, see [Troubleshooting](troubleshooting.md).

## Error responses

BOM request errors from the repository use `application/problem+json`. Read the `detail` field for the reason associated with the HTTP status.

| Status | Typical cause |
| --- | --- |
| `400 Bad Request` | Invalid BOM, unsupported or mismatched CycloneDX schema version, invalid URN or revision, or invalid search parameters. |
| `404 Not Found` | The requested BOM or revision is absent, or the path does not match the deployed API prefix. |
| `409 Conflict` | The supplied serial number and revision already exist. |
| `413 Request Entity Too Large` | The upload exceeds the [configured body limit](configuration.md). |
| `415 Unsupported Media Type` | The upload has a missing, malformed, or unsupported `Content-Type`. |
| `500 Internal Server Error` | An unexpected failure, such as a storage request error or unreadable statistics in an unpaged listing. |
