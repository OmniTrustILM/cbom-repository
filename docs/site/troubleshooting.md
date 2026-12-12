---
sidebar_position: 6
---

# Troubleshooting

## The process exits or the pod restarts

Start with the service logs. A missing or invalid required environment variable can stop the process before it opens the HTTP port. Check the [configuration reference](configuration.md) for required values and defaults.

The process also checks the configured bucket at startup. If the logs report a storage connection failure, check that the bucket exists, that the service can resolve and reach the S3 endpoint, and that its credentials can access the bucket. For an S3-compatible backend, confirm the region and [addressing style](configuration.md#s3-settings).

For a Kubernetes deployment, inspect the pod logs and events. Check the referenced Secret in the workload namespace and confirm that it contains the expected keys. See [Kubernetes with Helm](deployment.md#kubernetes-with-helm).

## Liveness succeeds but readiness fails

Liveness checks whether the process responds. Readiness also checks bucket access using the S3 `HeadBucket` operation. Readiness returns HTTP 503 when that check fails. The overall health endpoint includes the storage component and can return HTTP 200 with `DEGRADED`, so use readiness to decide whether to route traffic.

With the default prefix, query the service directly to distinguish a backend problem from a proxy or routing problem.

```bash
base_url=http://localhost:8080/api/v1
curl -sS -i "$base_url/health"
curl -sS -i "$base_url/health/readiness"
```

If the deployment changes the API prefix or service port, adjust the probes and proxy routes to match. See [HTTP settings](configuration.md#http-settings).

## S3 requests fail with a certificate error

Check the certificate hostname against the configured S3 endpoint. If the endpoint uses a private CA, add its certificate to the service's trust store. The chart supports PEM certificates through `trusted.certificates` and `global.trusted.certificates`. If an HTTPS proxy intercepts S3 connections, also check the proxy CA and whether the endpoint belongs in the proxy bypass list. See [Deployment](deployment.md).

## An upload fails

| Response | Check |
| --- | --- |
| HTTP 400 | Validate the JSON against its CycloneDX schema. Use `specVersion` `1.6` or `1.7` and make sure any version in the `Content-Type` header agrees. If the document supplies a serial number, it must be a UUID URN. |
| HTTP 409 | That serial number and document version already exist. Supply a new version for a new revision. |
| HTTP 413 | Check the service's `APP_HTTP_MAX_BODY_SIZE` limit and any limit enforced by an upstream proxy or ingress. The service defaults to 20 MiB. |
| HTTP 415 | Send `Content-Type: application/vnd.cyclonedx+json`. A generic JSON media type is rejected. |
| HTTP 500 | Check the service logs and bucket access. Verify that the credentials permit the required S3 operations and that the endpoint is reachable. |

For the upload contract and the difference between the schema and document versions, see [Upload a BOM](api.md#upload-a-bom).

## A document is missing from retrieval or search

- For HTTP 404 on a download, check the exact serial number and document version. List the available versions if you know the serial number.
- If documents disappeared after a deployment change, compare the S3 endpoint and bucket with the previous configuration. Changing the bucket switches the repository's storage location. Existing objects stay in the previous bucket.
- If a search omits documents you can retrieve directly, check the `after` watermark and follow every `Link` header with `rel="next"`. Include `limit` to see entries with missing or unreadable statistics and their warnings. See [Search for BOMs](api.md#search-for-boms).

## The ILM console cannot reach the repository

Try the configured repository URL from the operator's network and check the browser's network panel for connection, certificate, or CORS errors. For a cross-origin request, put the ILM web console's origin in `APP_HTTP_CORS_ALLOWED_ORIGINS` or the Helm value `cbomRepo.corsAllowedOrigins`. Include the scheme, host, and any non-default port. For example, use `https://ilm.example.net` for a console at that origin. See [HTTP settings](configuration.md#http-settings).
