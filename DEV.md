# Development guide

Follow the [Quickstart](docs/site/quickstart.md) to run CBOM Repository from source against a test bucket and exercise the HTTP API.

## Use the local Compose backend

Start RustFS and create the disposable bucket from the repository root.

If the previous Compose `minio-s3` container is still using ports 9000 or 9001, stop it with `docker stop minio-s3` or choose unused RustFS host ports before starting Compose.

```bash
make docker-compose-up
```

For the quickstart settings, use endpoint `http://localhost:9000`, region `eu-west-1`, bucket `czert`, and `rustfsadmin` for both credentials. The S3 API and console are bound to loopback. Set `CBOM_S3_PORT` or `CBOM_S3_CONSOLE_PORT` before starting Compose if you need different host ports. When you finish, `make docker-compose-down` removes the disposable containers and their volumes.

## Build and test

Run these commands from the repository root.

```bash
make build
make unit_test
```

The build produces `artifacts/svc`. The Go tests use mocked or faked S3 clients.
