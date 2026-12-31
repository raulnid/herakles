# Security

herakles treats its config as trusted: the operator's own input. It treats
everything that comes back from the probed services as untrusted.

- **Secrets stay out of the config and out of the output.** They are read from files or the environment (bounded to 1 MiB). Variable values never reach the logger. Every error is masked for each secret (including nested objects and lists), raw, URL-encoded, JSON- or HTML-escaped, and base64-encoded, also inside a longer text such as `user:password`. What the template functions `trim`, `lower`, `upper`, `sha256`, `sha512`, `base64` and `base64url` make of a secret is masked too. So is a value that a `secret: true` capture was about to take from a response, when the step that reads it fails. An `hmac_sha256` signature and secrets shorter than 4 characters are not.
- **Client keys are secrets too.** `key_file` is read from disk every cycle (bounded to 1 MiB), wiped from its temporary PEM buffer after parsing, and never logged: errors name the file, never its content.
- **Modern TLS by default.** TLS 1.2 is the floor for both `http` and `tcp` steps, and targets can require TLS 1.3 via `tls.min_version: "1.3"`. Targets with `insecure_skip_verify: true` emit a startup warning.
- **No template injection.** Templates come only from the config and run once per step. A captured value that contains `{{ ... }}` stays literal text.
- **No header injection.** Go rejects header values with line breaks, and herakles rejects line breaks and NUL bytes in multipart field names, filenames, and content types.
- **No log or terminal injection.** Every event is one line: line breaks, control characters (including ANSI escapes), Unicode line separators, and BiDi overrides in messages and attributes are sanitized.
- **Redirect credential and SSRF guards.** Redirects only follow `http` and `https`. From a redirect to another host or an HTTPS-to-HTTP downgrade on, `Authorization`, `Proxy-Authorization`, `Cookie`, `Referer`, and every header carrying a secret are stripped, also if the chain comes back to the first host. Cross-host redirects from non-loopback/non-link-local origins to loopback, unspecified, or link-local (IMDS `169.254.169.254`) addresses, their IPv6 forms (IPv4-mapped, NAT64, 6to4) and the IPv6 metadata endpoints of AWS and Google Cloud are blocked both before and after DNS resolution. Behind an HTTP proxy the proxy resolves the names, so only the check before DNS resolution applies: block those addresses in the proxy too. Steps can disable redirects with `follow_redirects: false`, and targets can restrict every request, redirect, TCP dial, and DNS query to an explicit `allowed_hosts` allowlist.
- **Bounded work.** Every step has a timeout. Response headers are capped at 1 MiB, non-transfer response bodies at 1 MiB (stopping decompression bombs early), transfer bodies at 4 GiB (or `assert.size`), and error excerpts at 200 bytes. `/metrics` bounds concurrent scrapes (`MaxRequestsInFlight`) and sends `X-Content-Type-Options: nosniff` and `Cache-Control: no-store`. A panicking module fails its step, not the process.
- **The container**, as shipped in the example manifests: static binary on distroless, non-root, read-only root filesystem, no capabilities, no service account token.

## Verifying releases

Release images and checksums are signed in CI with
[cosign](https://github.com/sigstore/cosign) keyless signing: the certificate
says which workflow, on which tag, of this repository signed them, and the
signature is logged in the public Rekor transparency log. There is no key to
leak. Pre-releases (`v0.3.0-rc.1`) are signed the same way, so these commands
work for them too: change the version.

The image is signed by digest. Verifying a tag resolves it to its digest:

```sh
cosign verify ghcr.io/raulnid/herakles:0.3.0 \
  --certificate-identity-regexp '^https://github\.com/raulnid/herakles/\.github/workflows/ci\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

The signed index also covers the SBOM and the SLSA provenance that buildx
attaches to it:

```sh
docker buildx imagetools inspect ghcr.io/raulnid/herakles:0.3.0 --format '{{ json .SBOM }}'
docker buildx imagetools inspect ghcr.io/raulnid/herakles:0.3.0 --format '{{ json .Provenance }}'
```

For the binaries, download `checksums.txt`, `checksums.txt.sigstore.json` and
your archive from the release, verify the checksums file, then the archive
against it:

```sh
cosign verify-blob checksums.txt \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github\.com/raulnid/herakles/\.github/workflows/ci\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum --check --ignore-missing checksums.txt
```

Releases up to v0.2.0 predate signing.
