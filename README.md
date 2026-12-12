# CBOM Repository

CBOM Repository validates and stores CycloneDX Cryptographic Bills of Materials (CBOMs) in an S3-compatible object store. Its HTTP API accepts uploads, retrieves documents by serial number and version, and searches for stored documents.

## Documentation

- [Overview](docs/site/index.md)
- [Quickstart](docs/site/quickstart.md)
- [Deployment](docs/site/deployment.md)
- [Upgrade from bundled MinIO](docs/site/migrate-bundled-minio.md)
- [Configuration reference](docs/site/configuration.md)
- [API usage](docs/site/api.md) and [OpenAPI specification](api/openapi.yaml)
- [Troubleshooting](docs/site/troubleshooting.md)

For Helm values and templates, see the [chart README](deploy/charts/cbom-repository/README.md). For local development, see the [development guide](DEV.md).

## Upload webhooks

Set `CBOM_WEBHOOK_CONFIG=/etc/cbom-webhooks/webhooks.yaml` to send signed notifications to your own HTTPS receivers after successful uploads. See the [webhook configuration example](docs/site/configuration.md#upload-webhooks).

Delivery is best effort. Continue polling `GET /v1/bom` to recover missed notifications. Installations with the default API prefix use `GET /api/v1/bom`.

## Recount legacy CBOM statistics

Run the standalone command from a source checkout with the repository's existing `APP_S3_*` environment settings. The upgraded service continues to serve existing CBOMs. Recounting is a separate operator action. [Configuration reference](docs/site/configuration.md)

```sh
go run ./cmd/cbom-recount
go run ./cmd/cbom-recount --dry-run
go build -o cbom-recount ./cmd/cbom-recount
```

Dry-run lists the bucket and reads object metadata. It reports legacy candidates with no statistics version marker, objects already marked version 2, objects with any other marker, and skipped objects. The candidate count is an estimate of rewrites since apply also checks the body and object settings. Dry-run credentials need `s3:ListBucket` on the bucket and `s3:GetObject` on its objects for HEAD requests.

Apply is supported for the MinIO image bundled by earlier Helm chart releases at version `RELEASE.2025-09-07T16-13-09Z` with plaintext storage. AWS S3 and other S3-compatible deployments support dry-run only. Set `APP_S3_ENDPOINT` to the MinIO endpoint. By selecting `chart-minio`, you confirm the release and that server-wide automatic encryption is disabled. The command checks that the endpoint identifies itself as MinIO and that the bucket has no default encryption or Object Lock. Apply credentials also need `s3:GetEncryptionConfiguration` and `s3:GetBucketObjectLockConfiguration` on the bucket and `s3:PutObject` on candidate keys. The same `s3:GetObject` permission allows reading candidate bodies.

```sh
go run ./cmd/cbom-recount --apply --storage-profile=chart-minio
```

Apply decodes up to 20 MiB per object. For larger historical uploads, pass a positive byte limit with `--max-bom-bytes` and allow memory for the decoded document. Oversized bodies and unsupported object settings, including a replication status, leave the object untouched. Apply reports those candidates as failures and exits nonzero. Candidates that disappear or change during apply are reported as skipped.

Run one apply process per bucket and pause overwrites, deletes, and metadata edits to legacy candidate keys until it finishes. Reads and uploads of new versions can continue. Copies run serially. By default, each subsequent attempt waits at least one second after the preceding attempt finishes. Change the rate with `--max-rewrites-per-second`. Rewritten objects keep their CBOM bytes, metadata version, and repository key. The copy may create an S3 version and advances the object's `LastModified` timestamp, which the API uses as `created_at`.

**Every rewritten object will reappear in every consumer's next `GET /v1/bom` run.** Consumers polling during a long apply see rewrites across multiple runs. Pacing reduces groups of rewrites with the same timestamp on the opening `after` page. Cursor continuation pages enforce the API's page limit. A consumer that polls infrequently can still see many rewrites at once. Core deduplicates replayed entries by `(serialNumber, version)` and corrects its own statistics at ingest. Run the recount before Core's first asset ingest when practical, or plan for the replay.

If apply is canceled or returns an error, check the rewrite, skip, failure, and unprocessed totals. Rerun the same command to inventory the current bucket and resume. Objects with a statistics version marker are excluded on each run.
