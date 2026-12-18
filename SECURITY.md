# Security Policy

## Reporting a vulnerability

Please report vulnerabilities privately through GitHub: open the repository's
**Security** tab and choose **Report a vulnerability**. Do not open a public
issue or pull request for a security problem.

Include what you found, how to reproduce it (a request, a crafted zip part,
or a configuration), and the version or commit you tested. You should get an
acknowledgement within a week.

## Supported versions

| Version | Supported |
|---------|-----------|
| latest `1.x` release (image tags `1`, `1.x`, `1.x.y`) | yes |
| `main` (image tag `latest`) | yes |
| older `1.x` releases | no: upgrade to the latest `1.x` |
| `dev` (image tag `test`) | no: for testing only |

Fixes go to the `dev` branch first, then to `main`, and are released as a new
patch or minor version. Release binaries carry SLSA build provenance; verify one
with `gh attestation verify <archive>.tar.gz --repo colin-stubbs/ct-archive-serve`.

## Scope

`ct-archive-serve` serves untrusted HTTP clients and reads zip parts that may
come from third parties (for example, archives downloaded by torrent), so
both request handling and zip parsing are in scope. See the Security section
of [README.md](README.md) for the design and what is left to a reverse proxy
(TLS, rate limiting, authentication).

## Verifying images

Images are signed with cosign keyless signing from the `image` workflow, and
carry SBOM and SLSA provenance attestations:

```sh
cosign verify ghcr.io/colin-stubbs/ct-archive-serve:latest \
  --certificate-identity-regexp '^https://github.com/colin-stubbs/ct-archive-serve/\.github/workflows/image\.yml@' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

docker buildx imagetools inspect ghcr.io/colin-stubbs/ct-archive-serve:latest \
  --format '{{ json .SBOM }}'
```
