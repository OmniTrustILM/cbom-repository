---
sidebar_position: 2
---

# Quickstart

Run CBOM Repository from a source checkout, store a sample CycloneDX document, and retrieve it over HTTP.

You need `curl`, the Go version specified in [`go.mod`](https://github.com/OmniTrustILM/cbom-repository/blob/main/go.mod), and a reachable S3-compatible bucket for testing. Have the bucket name, region, endpoint, and an access key and secret key that can list the bucket and write and read objects. See [S3 settings](configuration.md#s3-settings) for AWS S3 and addressing options.

## Start the repository

Build the binary from the root of your checkout.

```bash
go build -o ./cbom-repository ./cmd/cbom-repository
```

In Bash, replace the example storage settings with your bucket's settings and enter the access credentials when prompted. The example uses path-style addressing. For AWS S3, leave `APP_S3_ENDPOINT` empty and set the addressing style for your bucket. The service runs in the foreground and listens on port 8080. Use a local development machine on a trusted network.

```bash
(
  read -r -p 'S3 access key: ' s3_access_key
  read -r -s -p 'S3 secret key: ' s3_secret_key
  printf '\n'

  APP_S3_ENDPOINT=https://s3.example.net \
  APP_S3_REGION=eu-west-1 \
  APP_S3_BUCKET=cbom-demo \
  APP_S3_USE_PATH_STYLE=true \
  APP_S3_ACCESS_KEY="$s3_access_key" \
  APP_S3_SECRET_KEY="$s3_secret_key" \
  APP_HTTP_PORT=8080 \
  APP_HTTP_PREFIX=/api \
  ./cbom-repository
)
```

Open another terminal in the checkout and check readiness.

```bash
api_base=http://localhost:8080/api
curl -fsS "$api_base/v1/health/readiness"
```

Readiness returns HTTP 200 with `"status":"UP"` when the service can reach the bucket.

## Upload a sample CBOM

Create a document with one cryptographic algorithm. The repository reads the CycloneDX schema version from `specVersion` when the request uses the vendor media type without a version parameter.

```bash
sample=$(mktemp)
cat > "$sample" <<'JSON'
{
  "bomFormat": "CycloneDX",
  "specVersion": "1.7",
  "serialNumber": "urn:uuid:11111111-2222-4333-8444-555555555555",
  "version": 1,
  "components": [
    {
      "type": "cryptographic-asset",
      "name": "Example ECDH algorithm",
      "cryptoProperties": {
        "assetType": "algorithm",
        "algorithmProperties": { "algorithmFamily": "ECDH" }
      }
    }
  ]
}
JSON

curl -fsS -w '\nHTTP %{http_code}\n' \
  -H 'Content-Type: application/vnd.cyclonedx+json' \
  --data-binary "@$sample" \
  "$api_base/v1/bom"
rm "$sample"
```

The upload returns HTTP 201, the serial number and version, and `cryptoStats.cryptoAssets.algorithms.total` set to `1`. Repeating this upload to the same bucket returns HTTP 409 because that serial number and version already exist.

## Retrieve and find the document

Fetch version 1 by serial number, then search the bucket from the Unix epoch.

```bash
urn=urn:uuid:11111111-2222-4333-8444-555555555555

curl -fsS "$api_base/v1/bom/$urn?version=1"
curl -fsS "$api_base/v1/bom?after=0&limit=10"
```

The first request returns the CycloneDX document. The search returns a JSON array containing an entry with its serial number and version. See [API usage](api.md) for listing versions and following search pages.

## Clean up

Stop CBOM Repository with Ctrl+C in the terminal running it. To remove the sample from the test bucket, use your object store.

For a long-running installation, see [Deployment](deployment.md). If a check fails, see [Troubleshooting](troubleshooting.md).
