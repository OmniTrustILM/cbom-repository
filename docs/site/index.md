---
sidebar_position: 1
---

# CBOM Repository

CBOM Repository stores CycloneDX Cryptographic Bills of Materials (CBOMs) in an S3-compatible bucket. Clients upload documents over HTTP, retrieve a particular version by serial number, and look for documents added or changed since a previous search. The repository validates uploads and returns counts of the cryptographic assets they describe.

Use a producer such as CBOM Lens to discover cryptographic assets and generate the documents you upload.

| If you want to | Start here |
| --- | --- |
| Store and retrieve your first CBOM locally | [Quickstart](quickstart.md) |
| Deploy the service and connect it to object storage | [Deployment](deployment.md) |
| Look up environment variables and defaults | [Configuration reference](configuration.md) |
| Upload, retrieve, or search for documents from a client | [API usage](api.md) |
| Diagnose startup, health, upload, or browser errors | [Troubleshooting](troubleshooting.md) |

The [OpenAPI specification](https://github.com/OmniTrustILM/cbom-repository/blob/main/api/openapi.yaml) describes the HTTP request and response schemas.
