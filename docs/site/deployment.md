---
sidebar_position: 3
---

# Deployment

CBOM Repository serves an HTTP API and stores BOMs in an S3-compatible bucket. For Kubernetes, use the Helm chart with an existing backend or enable the chart's bundled MinIO. For a disposable local environment, follow the [quickstart](quickstart.md).

## Kubernetes with Helm

The chart requires Kubernetes 1.19 or later and Helm 3.8 or later. Select a namespace and provision the credentials in that namespace before installing. Use one of the storage configurations below in `values.yaml`.

Install a published chart by setting `CHART_VERSION` to the version you want to run. The example uses chart version `1.2.0`.

```bash
CHART_VERSION=1.2.0
helm upgrade --install ilm-cbom-repository \
  oci://hub.omnitrustregistry.com/ilm-helm/cbom-repository \
  --namespace ilm --version "$CHART_VERSION" --values values.yaml --wait
```

The version passed to Helm selects the chart package. The chart's `image.tag` selects the application image, or `image.digest` pins it by digest. Keep the image shipped by the selected chart unless you have verified that your override is compatible.

To install from a checkout, run `helm dependency build deploy/charts/cbom-repository` first. Use `./deploy/charts/cbom-repository` in place of the OCI URL and omit `--version`.

### Using an external S3 backend

Create the bucket before starting the service. Give the service credentials that can check and list the bucket, read objects and their metadata, and write objects, including multipart uploads. The service calls `HeadBucket` at startup and for its storage health check. Use a dedicated bucket for the repository.

Create a Kubernetes Secret named `cbom-s3-credentials` in the release namespace with the keys `access_key` and `secret_key`. The chart uses that Secret in place of its generated credentials. Use a name other than the chart-managed `cbom-repository-secret`.

```yaml
minio:
  enabled: false

cbomRepo:
  endpoint: "https://s3.example.net"
  region: "eu-west-1"
  bucket: "cbom-inventory"
  usePathStyle: true
  existingSecret: cbom-s3-credentials
```

Replace the example endpoint, region, and bucket with your backend settings. For AWS S3, set `endpoint: ""` to use SDK endpoint resolution, and choose the addressing style supported by your bucket. For external MinIO, use the S3 API endpoint, which is separate from the MinIO console.

### Using bundled MinIO

The chart installs its own MinIO StatefulSet only when `minio.enabled` is true. It then uses an init container to check for the configured bucket and create it if needed. Keep `cbomRepo.endpoint` at its default `http://minio-service:9000` unless you have changed the MinIO service endpoint. Provision storage using the cluster's default StorageClass, a selected `minio.persistence.storageClassName`, or an existing claim through `minio.persistence.existingClaim`.

```yaml
cbomRepo:
  existingSecret: cbom-s3-credentials

minio:
  enabled: true
  existingSecret: minio-environment
```

Create `cbom-s3-credentials` with the keys listed in the external S3 example. Its credentials must be able to access and, if needed, create the bucket on this MinIO server. Create `minio-environment` in the same namespace with `MINIO_ROOT_USER`, `MINIO_ROOT_PASSWORD`, and `MINIO_BROWSER` set to `on` or `off`. If using the MinIO console, also set `MINIO_BROWSER_REDIRECT_URL`. Set `minio.console.enabled` separately to control whether Helm configures the console port. Use a name other than the chart-managed `minio-secret`.

The two Secrets are independent. If a reference is empty, the chart generates that component's Secret from its literal values. Supply your own credentials before exposing the service. The chart defaults are for local testing.

### Check the deployment

The Service is a `ClusterIP` on port `8080` by default. Check it from your machine with a port forward.

```bash
kubectl --namespace ilm port-forward service/cbom-repository-service 8080:8080
```

In another terminal, check the repository and its storage backend.

```bash
curl --fail-with-body --silent --show-error http://localhost:8080/api/v1/health
```

Expect HTTP 200 and a top-level `status` of `UP`. The chart enables startup and readiness probes by default. Readiness checks whether the repository can reach the bucket. The optional liveness probe checks whether the HTTP process responds. See [Health endpoints](api.md#health-endpoints) for the probe paths and response details.

## Client access and TLS

The application accepts unauthenticated requests over plain HTTP. Keep the Service internal, or place a TLS-terminating reverse proxy or ingress in front of it and restrict access to trusted clients. Make sure upstream requests reach the repository routes, including the default `/api` prefix. If CBOM Lens submits directly to the repository, its built-in upload path is `/api/v1/bom`.

For ILM integration, choose a `cbomRepositoryUrl` that both ILM Core and the operator's browser can reach. The browser also needs to trust that endpoint's certificate. If the console and repository use different origins, configure [browser access](configuration.md#browser-access) with the ILM console's origin. Use HTTPS for the repository when the console is served over HTTPS.

For HTTPS to an S3 endpoint with a private CA, provide the CA bundle to the repository's trust store. With standalone Helm, pass a PEM bundle as `trusted.certificates`, for example with `--set-file trusted.certificates=ca.pem` on install or upgrade. The chart mounts it in the application container. Set the client-facing TLS certificate at the ingress or reverse proxy.

For an outbound proxy, set the chart's `httpProxy`, `httpsProxy`, or `noProxy` values as needed. When the repository should connect directly to an internal S3 endpoint, include that hostname in `noProxy`. The chart uses non-empty `global` proxy values ahead of their local equivalents.

## Outside Kubernetes

The application image is published under `hub.omnitrustregistry.com/ilm/cbom-repository`. Choose a release tag, supply the [HTTP and S3 environment variables](configuration.md), and ensure the bucket is reachable from inside the container. When running a source build, export the same variables before starting the binary. In either case, check the health endpoint before sending requests.

## Upgrade or uninstall

Keep the values file, credential references, and S3 location stable when upgrading. Pass the new chart version to the installation command above. Check health again after the rollout and confirm an existing BOM can still be retrieved.

To remove the release, use `helm uninstall ilm-cbom-repository --namespace ilm`. Manage retention of the bucket and any MinIO persistent volume claims separately from the release.

See the [Helm chart reference](https://github.com/OmniTrustILM/cbom-repository/blob/main/deploy/charts/cbom-repository/README.md) for the complete values list.
