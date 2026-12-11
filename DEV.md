# Development guide

Follow the [Quickstart](docs/site/quickstart.md) to run CBOM Repository from source against a test bucket and exercise the HTTP API.

## Use the local Compose backend

If your Docker environment can supply the `minio/minio:latest` and `minio/mc:latest` images from [the Compose file](docker-compose.yml), start the disposable backend from the repository root.

```bash
docker compose up -d minio-s3
docker compose run --rm createbuckets
```

For the quickstart settings, use endpoint `http://localhost:9000`, region `eu-west-1`, bucket `czert`, and `minioadmin` for both credentials. Use the backend on a trusted development network. When you finish, `make docker-compose-down` removes the disposable containers and their volumes.

## Build and test

Run these commands from the repository root.

```bash
make build
make unit_test
```

The build produces `artifacts/svc`. The Go tests use mocked or faked S3 clients and run without MinIO.
