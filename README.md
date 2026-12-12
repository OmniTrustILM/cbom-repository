# CBOM Repository

CBOM Repository validates and stores CycloneDX Cryptographic Bills of Materials (CBOMs) in an S3-compatible object store. Its HTTP API accepts uploads, retrieves documents by serial number and version, and searches for stored documents.

## Documentation

- [Overview](docs/site/index.md)
- [Quickstart](docs/site/quickstart.md)
- [Deployment](docs/site/deployment.md)
- [Configuration reference](docs/site/configuration.md)
- [API usage](docs/site/api.md) and [OpenAPI specification](api/openapi.yaml)
- [Troubleshooting](docs/site/troubleshooting.md)

For Helm values and templates, see the [chart README](deploy/charts/cbom-repository/README.md). For local development, see the [development guide](DEV.md).
