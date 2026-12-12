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
