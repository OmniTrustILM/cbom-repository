---
sidebar_position: 4
---

# Configuration reference

CBOM Repository reads environment variables at startup. Set them in the process environment or supply them through your container runtime. With Helm, set the corresponding chart values in your values file. The application defaults below apply when a variable is unset. Restart the service after changing its environment.

## HTTP settings

| Environment variable | Application default | Helm value | Purpose |
| --- | --- | --- | --- |
| `APP_HTTP_PORT` | `8080` | `service.port` | HTTP listen port. The Helm chart uses it for the container, Service, and default probes. |
| `APP_HTTP_PREFIX` | `/api` | `additionalEnv.variables` | Prefix prepended to every API route, including the health routes. Set it to an empty string to serve routes directly under `/v1`. |
| `APP_HTTP_MAX_BODY_SIZE` | `20971520` (20 MiB) | `additionalEnv.variables` | Maximum request body size in bytes. Use a positive integer. An upload exceeding the limit returns HTTP 413. |
| `APP_HTTP_CORS_ALLOWED_ORIGINS` | Empty | `cbomRepo.corsAllowedOrigins` | Comma-separated browser origins allowed to read cross-origin responses. See [Browser access](#browser-access). |

For example, set a 40 MiB upload limit with this Helm values fragment. If requests pass through a reverse proxy, check its upload limit too.

```yaml
additionalEnv:
  variables:
    - name: APP_HTTP_MAX_BODY_SIZE
      value: "41943040"
```

Keep `/api` when using the chart's built-in probes and connection test. The probe paths are fixed unless you supply custom probes under `image.probes`. If you change the prefix, update those paths and any client or gateway routes that use it, and verify health directly with the new URL.

### Browser access

When the ILM web console and CBOM Repository use different origins, the browser checks the repository's health from the console page. For a console at `https://ilm.example.net`, set `APP_HTTP_CORS_ALLOWED_ORIGINS` or `cbomRepo.corsAllowedOrigins` to `https://ilm.example.net`. Include a non-default port if your console uses one. Use the form `scheme://host[:port]` without a path or trailing slash. Empty disables CORS. Reserve `*` for local development.

CORS controls which browser origins can read cross-origin responses. The service accepts requests without application-level authentication, so enforce access for both reads and uploads at the network or proxy layer. See [Client access and TLS](deployment.md#client-access-and-tls).

## S3 settings

| Environment variable | Application default | Helm value | Purpose |
| --- | --- | --- | --- |
| `APP_S3_REGION` | Required | `cbomRepo.region` | Bucket region. The chart supplies `eu-west-1` by default. |
| `APP_S3_BUCKET` | Required | `cbomRepo.bucket` | Target bucket. The chart supplies `cbom-repo` by default. |
| `APP_S3_ENDPOINT` | Empty | `cbomRepo.endpoint` | Custom S3 API URL, including scheme and port if needed. Empty lets the AWS SDK resolve the endpoint. The chart supplies the bundled MinIO service URL by default, even when MinIO is disabled. |
| `APP_S3_ACCESS_KEY` | Required | `cbomRepo.existingSecret` key `access_key` | Static S3 access key. Without an existing Secret, the chart uses `cbomRepo.accessKey` to generate one. |
| `APP_S3_SECRET_KEY` | Required | `cbomRepo.existingSecret` key `secret_key` | Static S3 secret key. Without an existing Secret, the chart uses `cbomRepo.secretKey` to generate one. |
| `APP_S3_USE_PATH_STYLE` | `true` | `cbomRepo.usePathStyle` | With path-style addressing, requests use `endpoint/bucket`. Set `false` when your backend expects the bucket in the hostname. |

The service always authenticates with the explicit access key and secret key. Use a key pair that works without a session token. `APP_S3_ENDPOINT` changes endpoint resolution only. Supply a non-blank value for each required setting. Keep your bucket and its contents stable across upgrades. If you switch to a different bucket, the stored BOMs stay in the previous bucket.

See [Using an external S3 backend](deployment.md#using-an-external-s3-backend) for bucket permissions, credential Secrets, and storage options.

## Logging and downloads

| Environment variable | Application default | Helm value | Purpose |
| --- | --- | --- | --- |
| `APP_LOG_LEVEL` | `INFO` | `logging.level` | Log level. Use `DEBUG`, `INFO`, `WARN`, or `ERROR`. The process writes JSON logs to standard error. |
| `APP_CHECK_ON_FETCH` | `false` | `additionalEnv.variables` | When enabled, the service attempts to decode the stored bytes as a JSON object and fails the request on a decoding error. |

Use the corresponding dedicated Helm values for settings the chart already supplies. For other settings, use `additionalEnv.variables` or supply them from a ConfigMap or Secret through `additionalEnv.configMaps` or `additionalEnv.secrets`. Avoid defining the same environment variable in multiple places. Direct container environment entries take precedence over values brought in through `envFrom`.

See the [Helm chart reference](https://github.com/OmniTrustILM/cbom-repository/blob/main/deploy/charts/cbom-repository/README.md) for all chart options.

## Upload webhooks

Set `CBOM_WEBHOOK_CONFIG` to the path of a YAML file and restart the service. When the variable is unset, there are no webhook deliveries. An empty `webhooks: []` list also disables delivery. Invalid configuration for an enabled receiver fails startup. Receivers can be any HTTPS service that can verify the signature.

Save a configuration such as this one in `/etc/cbom-webhooks/webhooks.yaml`.

```yaml
webhooks:
  - name: inventory
    url: https://inventory.example.com/webhooks/cbom
    enabled: true
    includeDocument: false
    secretRef: /var/run/secrets/cbom-webhook/inventory
    customHeaders:
      X-System-ID: cbom-repository
    timeoutMs: 5000
    retryPolicy:
      maxRetries: 3
      backoffMs: 1000
```

| Field in each `webhooks` entry | Default | Accepted values |
| --- | --- | --- |
| `name` | Required | Unique receiver name up to 128 bytes. Appears in delivery logs. |
| `url` | Required | Absolute HTTPS URL without user info or a fragment. TLS certificates are verified and redirects are refused. |
| `secretRef` | Required | Path to a file containing a distinct `whsec_` signing secret for the receiver. Store 24 to 64 random bytes as standard Base64 after the prefix. |
| `enabled` | `true` | Boolean. Disabled entries are skipped. |
| `includeDocument` | `false` | Boolean. Opt in to the stored CBOM and its S3 metadata. |
| `customHeaders` | Empty | Map of header names to string values. Signing, content and connection headers are reserved. Keep signing keys in their own mounted files. |
| `timeoutMs` | `5000` | Integer from 1 to 60000. Applies separately to an S3 read in full mode and to an HTTPS request. |
| `retryPolicy.maxRetries` | `3` | Integer from 0 to 10. Counts attempts after the first one. |
| `retryPolicy.backoffMs` | `1000` | Integer from 1 to 60000. The retry delay grows exponentially with jitter up to 60 seconds. |

With Helm, create a ConfigMap named `cbom-webhooks` containing the YAML under the `webhooks.yaml` key, and a Secret named `cbom-webhook-keys` containing the signing secret under the `inventory` key. Mount both with these chart values. If the YAML contains confidential custom header values, mount that file from a Secret instead of a ConfigMap.

```yaml
additionalEnv:
  variables:
    - name: CBOM_WEBHOOK_CONFIG
      value: /etc/cbom-webhooks/webhooks.yaml
additionalVolumes:
  - name: webhook-config
    configMap:
      name: cbom-webhooks
  - name: webhook-keys
    secret:
      secretName: cbom-webhook-keys
additionalVolumeMounts:
  - name: webhook-config
    mountPath: /etc/cbom-webhooks
    readOnly: true
  - name: webhook-keys
    mountPath: /var/run/secrets/cbom-webhook
    readOnly: true
```

### Event body

Each successful upload generates one `cbom.uploaded` event for the stored numeric version. The event includes the same statistics as the upload response and an RFC 3339 `created_at` timestamp marking upload completion. For example, an upload containing no cryptographic assets sends this JSON body by default.

```json
{
  "event": "cbom.uploaded",
  "serialNumber": "urn:uuid:550e8400-e29b-11d4-a716-446655440000",
  "version": 1,
  "created_at": "2026-03-15T13:00:00.123Z",
  "cryptoStats": {
    "cryptoAssets": {
      "total": 0,
      "algorithms": {"total": 0},
      "certificates": {"total": 0},
      "protocols": {"total": 0},
      "relatedCryptoMaterials": {"total": 0}
    }
  }
}
```

When `includeDocument` is enabled, the same event also contains these two fields. `cbom` contains the exact stored JSON bytes. `metadata` comes from the same S3 read. Reading an object by its S3 version ID requires `s3:GetObjectVersion` on AWS. A read without a version ID uses `s3:GetObject`.

```json
{
  "metadata": {
    "s3Key": "urn:uuid:550e8400-e29b-11d4-a716-446655440000-1",
    "size": 120,
    "etag": "\"example-etag\"",
    "contentType": "application/json",
    "uploadedAt": "2026-03-15T13:00:00Z"
  },
  "cbom": {"bomFormat":"CycloneDX","specVersion":"1.6","serialNumber":"urn:uuid:550e8400-e29b-11d4-a716-446655440000","version":1}
}
```

### Signature verification and delivery

Every request is an HTTP POST with `Content-Type: application/json` and three [Standard Webhooks](https://github.com/standard-webhooks/standard-webhooks/blob/main/spec/standard-webhooks.md) headers.

| Header | Meaning |
| --- | --- |
| `webhook-id` | Base64url event ID generated from 128 random bits. The same ID is used for retries. |
| `webhook-timestamp` | Unix seconds for this delivery attempt. |
| `webhook-signature` | `v1,<base64 HMAC-SHA256>` of `webhook-id.webhook-timestamp.body`, using the Base64-decoded secret after removing its `whsec_` prefix. |

Verify the signature over the raw request body with a constant-time comparison. Reject timestamps more than five minutes from the receiver's current time. Deduplicate using `webhook-id` and keep that record for at least the configured retry window. Return a 2xx status to acknowledge delivery.

Each receiver has one active delivery and up to 16 queued events per replica. Any non-2xx response, transport failure, or payload assembly error consumes an attempt. A full queue drops the new event for that receiver. Logs report attempts, drops and exhausted retries, and omit signing secrets and custom header values.

Delivery is best effort. A restart, outage, or full queue can cause missed events. Reconcile with cursor-based polling of `GET /v1/bom`, or `GET /api/v1/bom` with the default prefix. Use the event's `serialNumber` and numeric `version` to fetch the corresponding document. See [API usage](api.md).

### Multiple repository replicas

Use the same S3 bucket and receiver configuration across replicas. The S3 backend must support conditional object creation with `If-None-Match: *` for both single-part and multipart uploads. Concurrent uploads for an explicit serial number and version yield one successful write and a conflict for the other writers. Automatic version assignment retries against the shared bucket before reporting a conflict. During a rolling upgrade, duplicate protection applies once all the writers use conditional creation.

For Helm, set `global.replicaCount: 2` or higher and `minio.enabled: false`. Use `cbomRepo.endpoint` and the bucket credentials to connect every replica to the same external S3-compatible service. See [Using an external S3 backend](deployment.md#using-an-external-s3-backend).

The replica that stores a CBOM queues its event locally. Other replicas keep accepting uploads if it stops. Notifications queued or in progress on the stopped replica can be lost. Delivery order across replicas can differ from upload order. Continue polling the shared feed to reconcile.
