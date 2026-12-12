---
sidebar_position: 3
---

# Deployment

CBOM Repository serves an HTTP API and stores BOMs in an S3-compatible bucket. For Kubernetes, connect the Helm chart to an external S3-compatible backend. For a disposable local environment, follow the [quickstart](quickstart.md).

## Kubernetes with Helm

The chart requires Kubernetes 1.19 or later and Helm 3.8 or later. Select a namespace and provision the credentials in that namespace before installing. Set the storage configuration below in `values.yaml`.

Set `CHART_VERSION` to the published chart version you want to run.

```bash
CHART_VERSION="<published-chart-version>"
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
cbomRepo:
  endpoint: "https://s3.example.net"
  region: "eu-west-1"
  bucket: "cbom-inventory"
  usePathStyle: true
  existingSecret: cbom-s3-credentials
```

Replace the example endpoint, region, and bucket with your backend settings. For AWS S3, set `endpoint: ""` to use SDK endpoint resolution, and choose the addressing style supported by your bucket. For external MinIO, use the S3 API endpoint, which is separate from the MinIO console.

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

If the release already uses an external S3 backend, keep its existing values, credentials, and bucket when upgrading. Pass the new chart version to the installation command above, check health after rollout, and retrieve an existing BOM. If the previous release uses bundled MinIO, [migrate the bucket before upgrading](migrate-bundled-minio.md).

To remove the release, use `helm uninstall ilm-cbom-repository --namespace ilm`. Manage retention of the external bucket through your storage provider.

See the [Helm chart reference](https://github.com/OmniTrustILM/cbom-repository/blob/main/deploy/charts/cbom-repository/README.md) for the complete values list.
