---
sidebar_position: 7
---

# Upgrade CBOM Repository from bundled MinIO

If your CBOM Repository already uses an external S3 bucket, upgrade with your existing `cbomRepo` values and credentials. If your current Helm release runs MinIO with `minio.enabled: true`, migrate its bucket before upgrading. The new chart expects the destination bucket to exist and removes the bundled MinIO workload and bucket initializer.

Keep the public CBOM Repository URL so clients can continue using their existing connection settings.

## 1. Prepare the destination and a recovery point

1. Record the current chart and image versions, source S3 API endpoint, region, bucket, and MinIO PVC. Record whether the bucket uses S3 versioning, Object Lock, encryption, or lifecycle rules. Check that the selected transfer method supports the features and data you need to preserve.
2. Take a consistent backup of the MinIO volume and verify that it can be restored. Keep the previous Helm chart, its values, and the source credentials available for rollback. Verify that the upgrade will retain the source PVC or that you can restore it independently of the Helm release.
3. Provision a dedicated bucket on your chosen backend, such as Amazon S3 or a self-hosted S3-compatible service. Verify that the Repository namespace can reach the S3 API endpoint with the configured region, addressing style, and TLS trust. Verify `HeadBucket`, `ListObjectsV2`, `HeadObject`, `GetObject`, and object writes, including multipart uploads. Create an application Secret in that namespace with the S3 access key and secret key under `access_key` and `secret_key`. Use a key pair that works without a session token. [External S3 configuration](configuration.md#s3-settings)

## 2. Choose and rehearse a transfer method

Keep the previous chart running as the migration source. Rehearse the transfer on a restored copy before changing the deployed endpoint.

**To preserve existing API results, preserve the original S3 timestamps.** CBOM Repository derives `created_at`, incremental query results, and paginated order from the timestamps returned by `ListObjectsV2` and `HeadObject`. An ordinary copy can assign a new timestamp to old objects, making them appear in incremental queries again. Verify the source and destination values at the precision the Repository uses. [CBOM feed and pagination](api.md#run-an-incremental-import) · [S3 copy behavior](https://docs.aws.amazon.com/AmazonS3/latest/userguide/copy-object.html)

### RustFS migration command

The reference migration was tested with RustFS **1.0.6 and 1.0.7**. The importer checks whether your RustFS target can reproduce the source object through its replication API. The supported bucket profile uses unversioned, unencrypted MinIO and RustFS buckets with Object Lock disabled. It covers standard storage objects up to 5 GiB without archive or automatic expiration settings. Rehearse with the RustFS release you plan to use and the same bucket configuration.

Pause uploads and other writes to both buckets and let in-flight operations finish. For each endpoint, set `ENDPOINT`, `REGION`, `BUCKET`, `ACCESS_KEY`, and `SECRET_KEY` with the `SOURCE_S3_` or `TARGET_S3_` prefix. Use the direct S3 API endpoints and inject two distinct credential sets through your usual secret mechanism. Both sets need bucket inspection, versioning, encryption and Object Lock reads, object listing and reads, and object tag reads. The target credential also needs permission to receive RustFS replication writes and to write tags on tagged objects.

Run the command from a source checkout matching the external-only Helm chart release you intend to install. Allow temporary disk space for the largest object in the source bucket.

```bash
go run ./cmd/cbom-migrate --apply
```

The command copies only missing objects. It reads back the first new object and compares its bytes, metadata, and both S3 timestamps before it copies the rest. If that first check fails, the target may contain the one object just written. Use a fresh target bucket for the next rehearsal or inspect and clear that failed copy before retrying. The command compares both inventories again after the transfer. Run `go run ./cmd/cbom-migrate` for read-only verification. Proceed to the upgrade after the command reports a verified snapshot.

### Other S3 destinations or storage profiles

Choose a transfer method supported by your destination for your source profile. Verify on the restored copy that it preserves object keys, downloaded bytes, user metadata, and both S3 timestamps. Include tags, object version history, delete markers, and retention settings if your deployment uses them. Configure destination-side access and encryption before cutover. Pause writes to both buckets for the final transfer and compare the drained source and destination before changing the endpoint.

Some destinations assign their own modification time on import. If your method changes the timestamps, the migrated bucket can still be readable, but the Repository will produce different timestamps and incremental results. Keep using the source until you have a method that preserves those values if your upgrade requires identical API behavior. [S3 system-controlled object metadata](https://docs.aws.amazon.com/AmazonS3/latest/userguide/UsingMetadata.html#system-defined-object-metadata)

## 3. Upgrade the release and switch storage

Edit the complete set of values you use to deploy CBOM Repository. Remove the `minio` block and set the target under `cbomRepo`. Keep your other release overrides. The example uses a path-style S3 endpoint and an existing Secret.

```yaml
cbomRepo:
  endpoint: "https://s3.example.net"
  region: "eu-west-1"
  bucket: "cbom-inventory"
  usePathStyle: true
  existingSecret: cbom-s3-credentials
```

Use the destination's S3 API endpoint. With AWS S3, set `endpoint: ""` for SDK endpoint resolution and select the addressing style supported by your bucket.

For a release managed directly by Helm, apply the pinned external-only chart and your updated values. Set `CHART_VERSION`, `RELEASE`, and `NAMESPACE` for your deployment first.

```bash
helm upgrade "$RELEASE" oci://hub.omnitrustregistry.com/ilm-helm/cbom-repository \
  --namespace "$NAMESPACE" --version "$CHART_VERSION" \
  --reset-values --values values.yaml --wait
```

`--reset-values` starts from the new chart defaults, so include all your current release overrides in `values.yaml`. For Argo CD, make the equivalent chart pin and values change in Git. Sync the target storage and credentials first, complete the migration, then sync CBOM Repository. Review pruning for the cutover so the source remains recoverable until acceptance. [Helm upgrade](https://helm.sh/docs/helm/helm_upgrade/) · [Argo CD and Helm](https://argo-cd.readthedocs.io/en/stable/user-guide/helm/)

## 4. Verify CBOM Repository and resume operation

1. Confirm CBOM Repository readiness at `/api/v1/health/readiness` with the default API prefix. Retrieve a known CBOM by serial number and revision. If it has an `original`, confirm that download as well. Compare the returned bytes, revision listing, `created_at`, and statistics with the source baseline.
2. Compare paged and unpaged listings with the source baseline, including a representative `after` query and its cursor continuation. After resuming uploads, verify that a new CBOM and a new revision can be uploaded, fetched, and discovered through the incremental API. If downstream systems consume the feed, verify their next sync using their existing checkpoint.
3. Keep the source backup and rollback artifacts until the migration is accepted. Then retire the former MinIO workload, credentials, and console route. If pruning is disabled, remove the retired resources explicitly after confirming the active configuration no longer references them.

## Roll back

If validation fails before writes resume, restore the previous chart and source endpoint using the retained MinIO volume or the verified backup. In GitOps, restore the previous chart revision and values in Git, then sync. Verify readiness and retrieve a known CBOM before resuming activity.

If the destination has accepted writes, pause writes again. Reconcile and verify the destination-only changes, including their feed timestamps, before repointing the service to MinIO. Keep both stores until that reconciliation is complete.
