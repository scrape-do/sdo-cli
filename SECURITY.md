<!-- SPDX-License-Identifier: Apache-2.0 -->
# Security Policy

`sdo-cli` ships the `sdo` binary, the official command-line interface for Scrape.do. It also bundles a Model Context Protocol (MCP) server, started with `sdo mcp serve`, that exposes Scrape.do operations as tools to MCP-capable hosts. This document describes how to report vulnerabilities and the security properties you can rely on.

## Supported Versions

Security fixes land on the latest released minor version. We recommend always running the most recent release of the `sdo` binary.

| Version | Supported |
| ------- | --------- |
| Latest minor release | Yes |
| Older releases | No — please upgrade |

Upgrade with `brew upgrade sdo`, `scoop update sdo` or `go install github.com/scrape-do/sdo-cli/cmd/sdo@latest`, or download the latest release. `sdo` tells you after a command when a newer one exists, and `sdo version --check` asks on demand (see [Privacy and Telemetry](#privacy-and-telemetry)).

## Reporting a Vulnerability

**Do not open a public issue for security problems.**

Report privately through GitHub's [Security Advisories](https://github.com/scrape-do/sdo-cli/security/advisories/new) on this repository. If you cannot use that channel, email **support@scrape.do** with:

- A description of the issue and its impact.
- The exact `sdo` version (`sdo version`), OS, and architecture.
- Minimal steps or a proof of concept to reproduce.
- Whether the issue is in the CLI itself, the bundled MCP server (`sdo mcp serve`), or token handling.

PGP is available on request.

### What to Expect

- **Acknowledgement** within 3 business days.
- **Triage and severity assessment** within 7 business days.
- **Fix and coordinated release:** target **30 days** for High/Critical severity,
  **90 days** for Low/Moderate. If we expect to exceed these, we'll tell you and
  agree on a revised timeline.
- Credit in the advisory and release notes, unless you ask to remain anonymous.

Severity is assessed using CVSS v3.1, with weight given to token exposure and
to data/instruction boundary impact for the CLI and its bundled MCP server.

Governance is **Solo + AI**: the founder is the sole approver of every change, including security fixes. Contributions are accepted under **DCO sign-off** (`Signed-off-by` trailer), not a CLA. There is no committee and no external maintainer who can independently merge a fix; this keeps the trust boundary small and auditable.

We ask reporters to keep the issue private until a fixed release is available, or
until 90 days have passed if no fix has shipped — whichever comes first. We're
happy to coordinate a disclosure date with you.

## GHSA → CVE Process

We coordinate disclosure through GitHub's advisory system:

1. **Triage.** We confirm the report and assign a severity within the timelines above.
2. **Draft GHSA.** We open a private GitHub Security Advisory (GHSA) for the
   repository, listing affected versions, the fixed version, severity, and
   workarounds. The reporter is credited unless they ask to remain anonymous.
3. **Fix privately.** Where the change is sensitive, we develop and review the fix
   in a private fork tied to the advisory.
4. **Request CVE.** We use GitHub as a CVE Numbering Authority (CNA) to request a
   **CVE ID** through the advisory. The CVE is linked to the GHSA.
5. **Release.** We publish a patched release of the latest minor (a new Git tag),
   reference the advisory in the changelog, and retract affected versions with
   `retract` directives in `go.mod` where applicable.
6. **Publish.** We publish the GHSA — which propagates the CVE to the GitHub
   Advisory Database and the Go vulnerability database (`vuln.go.dev`) — so users
   running `govulncheck` and dependency scanners are alerted automatically.

## Token Handling

`sdo` authenticates to the Scrape.do API with a single API token. There is no username/password, OAuth, or session cookie — token-only.

- **Precedence:** `--token` > the `SDO_TOKEN` environment variable > the per-user config file written by `sdo auth login`. `sdo auth status` names the source in use and never prints the token.
- **Avoid `--token` on shared machines.** Flag values are visible in the process list (`ps`, `/proc`) and are commonly captured in shell history. Prefer `sdo auth login` or `SDO_TOKEN` from a secrets manager.
- **The config file** lives at `<user config dir>/sdo/config.json` (`$XDG_CONFIG_HOME` or `~/.config` on Linux, `~/Library/Application Support` on macOS, `%AppData%` on Windows), or at `SDO_CONFIG_FILE`. `sdo auth login` reads the token without echoing it when stdin is a terminal, creates the directory with mode `0700` (and narrows the default `<user config dir>/sdo` to `0700` if you own it and it is wider), and writes the file atomically: to a new mode-`0600` file in the same directory that is then renamed over the target, so the token never sits in a file others can read, even if one existed with wider permissions. It refuses a config path that is a symlink or not a regular file, on both write and read, and refuses to read a file readable by group or others; on Unix the file is opened with `O_NOFOLLOW` and its type and mode are checked on the opened file, so a link swapped in after the check is refused too.
- **HTTPS only.** The token is sent only to the configured Scrape.do API base (default `https://api.scrape.do` and `https://q.scrape.do`; override with `SDO_BASE_URL` / `SDO_ASYNC_BASE_URL`). A plain-`http` base is refused unless its host is `localhost`, `127.0.0.1` or `::1`, or you pass `--insecure-http` — which sends the token in cleartext. Redirects are never followed, so a `3xx` cannot carry the token elsewhere.
- **Redaction.** The CLI's own messages — errors and the metadata lines on stderr — have the token (literally and percent-encoded) and credential-shaped values (`token=…`, `api_key=…`, `"access_token": "…"`, `X-Token: …`) replaced with `***`. Data you asked for — page content (`sdo scrape`, `sdo jobs result`), raw plugin bodies, and the JSON output of `sdo plugin`, `sdo jobs …` and `sdo account` — is written as delivered, except that the token itself (8 characters or longer, literally and percent-encoded, in JSON keys and values alike) is masked: a credential-shaped string that belongs to the data, such as a `?token=` link on a scraped page, is left alone.
- **Token hygiene.** Surrounding whitespace is trimmed from every token source; a token with whitespace, control or non-ASCII characters inside is refused before any request, with an error naming its source.
- The token is never logged. The only file it is written to is the config file above, and only by `sdo auth login`. The only other files `sdo` writes are the ones you name with `sdo scrape --output-file`, written with mode `0600` through a temporary file renamed over the target (an existing file is replaced, not reused with its old mode); a symlink or non-regular file at that path is refused. The one file `sdo` writes on its own is the release notice's cache (see [Privacy and Telemetry](#privacy-and-telemetry)), which holds a time and a release tag.
- **Terminal output.** Control characters (C0 except newline and tab, DEL, C1, and invalid UTF-8 bytes) in API- or target-supplied text printed to stderr are escaped. A body with NUL or ESC bytes is not written to a terminal unless you pass `--raw`.

Treat your token like a password. Rotate it immediately if you believe it has been exposed; rotation is done from your Scrape.do dashboard and invalidates the old token.

## Bundled MCP Server

`sdo mcp serve` runs a local MCP server so MCP hosts (editors, agents, assistants) can call Scrape.do through `sdo`. This introduces a classic **confused-deputy** risk: the MCP host, not the human, decides when to invoke tools, so the server must never act on its own initiative or on ambient instructions hidden in fetched content.

Design properties that bound this risk:

- **Explicit tool calls only.** The server performs an action *only* in response to a structured MCP tool invocation from the connected host. It does not poll or schedule background work, and it never asks whether a newer release exists: `sdo mcp serve` contacts nothing but the Scrape.do API.
- **Untrusted content is fenced.** Scraped pages, plugin output and error text written by the gateway or the target are returned between `--- BEGIN UNTRUSTED CONTENT <nonce> ---` and `--- END UNTRUSTED CONTENT <nonce> ---` lines. The nonce is random per response and is the primary control: a page cannot know it, so it cannot print the real closing line and continue in the server's voice. As a second layer, marker look-alikes inside the content are neutralized — any "untrusted content" phrase and any line shaped like a marker line (three or more dashes, then BEGIN or END) — after folding Unicode tricks away: compatibility forms (NFKC), zero-width and other format characters, combining marks, no-break and other Unicode spaces and dashes, and Cyrillic, Greek and other letters that imitate Latin ones. Server metadata (status, cost when known, URL) is a separate content item, and binary responses (images, PDFs) are described, not returned. This makes the trust boundary visible to the model; it does not make a model immune to instructions in page text.
- **Bounded output.** Each tool result carries at most 128 KiB of outside text; truncation is stated outside the fenced block.
- **Token stays server-side.** The token is read by the `sdo` process (same precedence as the CLI) and held only there. It is **not** a tool argument, and every tool result — success or error — passes through the same redaction as CLI output before it reaches the host, so a gateway or plugin that echoes the token cannot hand it to the model.
- **Validated input.** Tool arguments are checked against each tool's closed input schema before anything is sent: an unknown argument or a mistyped value is a JSON-RPC `-32602` error, never silently dropped or coerced. Plugin routes chosen by the model are checked against the documented route shape (no `../`, `?` or `#`), and plugin parameters cannot carry a `token`.
- **Bounded, cancellable work.** At most 4 tool calls run at once; a `notifications/cancelled` from the host abandons the call (and its gateway request) and suppresses its reply. The scrape tools and the two job-creating tools spend credits; each tool description says whether it does.
- **Local transport.** The server communicates over local stdio with the host process that launched it. It does not open a network listener.
- **No privilege escalation.** MCP tools expose the same Scrape.do operations the CLI already offers under the same token.

Only connect the bundled MCP server to MCP hosts you trust, and scope the token to the access level the workload actually needs.

## Privacy and Telemetry

**`sdo` collects no telemetry.** There is no analytics, no usage reporting and no crash phone-home. The only outbound traffic is the API requests you explicitly make to Scrape.do, identified by the `User-Agent` header `sdo-cli/<version>` and nothing else (no OS, no runtime version), plus the one exception below: a question to GitHub about the latest release. The bundled MCP server has no exception: `sdo mcp serve` contacts nothing but the Scrape.do API.

The exception is a single anonymous `GET https://api.github.com/repos/scrape-do/sdo-cli/releases/latest`. It carries no token or credential of any kind (the Scrape.do token is not even read), no query and no body, and nothing identifying beyond the same `User-Agent` header; GitHub sees your IP address, as any server you connect to does. It does not follow redirects, gives up after 5 seconds, reads at most 64 KiB, and takes one thing from the response, a release tag that matches `vMAJOR.MINOR.PATCH`: no other text from it is printed, stored or logged. Two things send this request, and nothing else does:

- **`sdo version --check`**, once each time you run it. It does not read or write the cache described below, and the settings below do not affect it.
- **The release notice.** After `sdo scrape`, `sdo plugin`, an `sdo jobs` subcommand, `sdo account` or `sdo usage` has succeeded, `sdo` prints two lines on stderr when a release newer than the one you run exists. To know, it sends the request above at most once every 24 hours, in the background while one of those commands runs. The command never waits for it: when the command ends first, the request is abandoned.

  Before it sends the request, `sdo` records the attempt in `<user cache dir>/sdo/update-check.json` (`$XDG_CACHE_HOME` or `~/.cache` on Linux, `~/Library/Caches` on macOS, `%LocalAppData%` on Windows). An attempt that failed or was abandoned is therefore not repeated within 24 hours either, and when the file cannot be written nothing is sent. Only commands started at the same moment, before the first has recorded its attempt, can each send one. The file holds the time of the last attempt and the latest release tag, and nothing else. Its directory is created with mode `0700`; the file is written with mode `0600` to a temporary file that is renamed over it, so a symlink at that path is replaced, not written through. A cache file that cannot be read, is not a regular file, or does not hold what `sdo` writes is treated as missing, never as an error.

  The release notice is off entirely (nothing sent, nothing written, nothing printed) when any of these holds:

  - `SDO_NO_UPDATE_CHECK` is set to anything but the empty string, e.g. `SDO_NO_UPDATE_CHECK=1`;
  - the `CI` environment variable is set;
  - stderr is not a terminal, as when it is piped or redirected;
  - the command is any other one: `sdo mcp serve`, `sdo auth`, `sdo version`, `sdo help`, `sdo completion` and the shell's completion requests, or a command line that was refused;
  - the binary is not a release build: built from a source tree, rather than taken from a release archive (which Homebrew and Scoop install) or installed with `go install github.com/scrape-do/sdo-cli/cmd/sdo@latest` (or `@vX.Y.Z`).

  The notice follows only a command that succeeded. It never changes a command's stdout or its exit code, and it prints no text from the network or from the cache file: only the version built into the binary and the validated tag.

## Supply-Chain Integrity

- `sdo` is built on the `sdo-go` SDK, which is tested against a cross-language conformance corpus shared by every Scrape.do SDK. Development is **TDD-first**: changes ship with tests, and CI enforces formatting, `go vet`, the race detector, a coverage floor, secret scanning, `govulncheck`, OSV scanning and a drift check on the command/MCP surface.
- Dependencies and the SHA-pinned GitHub Actions are kept current by Dependabot, with a 7-day cooldown before a new release is proposed.
- Releases are built from tagged commits on `main` by GoReleaser, published only after approval in a protected `release` environment. For version X.Y.Z (the tag `vX.Y.Z`) a release holds:
  - `sdo_X.Y.Z_<os>_<arch>.tar.gz` for `linux` and `darwin`, and `sdo_X.Y.Z_windows_<arch>.zip`, each for `amd64` and `arm64` (e.g. `sdo_X.Y.Z_darwin_arm64.tar.gz`). Each archive holds the `sdo` binary (`sdo.exe` on Windows), `LICENSE`, `NOTICE`, `README.md`, `CHANGELOG.md` and `THIRD_PARTY_LICENSES.txt`, the license and notice texts of the Go runtime and every module linked into the binary.
  - `<archive>.sbom.json`, an SPDX SBOM per archive (e.g. `sdo_X.Y.Z_linux_amd64.tar.gz.sbom.json`).
  - `checksums.txt`, the SHA-256 of every file above, and `checksums.txt.cosign.bundle`, a cosign keyless signature for it, signed by the release workflow's GitHub OIDC identity and recorded in the Rekor transparency log.

  To verify a download (cosign v3):

  ```bash
  cosign verify-blob checksums.txt \
    --bundle checksums.txt.cosign.bundle \
    --certificate-identity "https://github.com/scrape-do/sdo-cli/.github/workflows/release.yml@refs/tags/vX.Y.Z" \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com
  sha256sum --ignore-missing -c checksums.txt
  ```

- Final releases are also published to the Homebrew tap [`scrape-do/homebrew-tap`](https://github.com/scrape-do/homebrew-tap) (`Formula/sdo.rb`) and the Scoop bucket [`scrape-do/scoop-bucket`](https://github.com/scrape-do/scoop-bucket) (`bucket/sdo.json`); release candidates are not. The formula and the manifest build nothing and hold no binaries: they point at the release's archives on GitHub and pin each one by the SHA-256 that the cosign-signed `checksums.txt` gives it, which Homebrew and Scoop check before installing. The release build generates them from `checksums.txt` before approval; after the GitHub Release exists, a job that runs no repository code checks every URL and hash in them against `checksums.txt` again, then commits them through GitHub's API, with a short-lived token of a GitHub App that is installed on those two repositories only and may write their contents and nothing else. GitHub signs those commits, as the organisation requires for every commit.

  Homebrew keeps the archive it installed in its cache, so a Homebrew user can still verify it against the signed release: download `checksums.txt` and `checksums.txt.cosign.bundle` of the installed version from the GitHub Release, run `cosign verify-blob` as above, then compare

  ```bash
  shasum -a 256 "$(brew --cache scrape-do/tap/sdo)"   # the archive Homebrew installed
  grep '_darwin_arm64.tar.gz$' checksums.txt           # your platform's line: the same hash
  ```

- Sibling repositories under the same governance: [`sdo-go`](https://github.com/scrape-do/sdo-go) (the Go SDK this CLI is built on), [`sdo-mcp`](https://github.com/scrape-do/sdo-mcp) (the standalone MCP server), [`sdo-sdk-python`](https://github.com/scrape-do/sdo-sdk-python) and [`sdo-sdk-js`](https://github.com/scrape-do/sdo-sdk-js).

## Scope

In scope:

- The `sdo` binary and its subcommands.
- The bundled MCP server (`sdo mcp serve`), including token isolation and the confused-deputy properties above.
- Token handling and redaction.

Out of scope:

- The Scrape.do API service itself — email **support@scrape.do** and say the issue is in the Scrape.do service itself rather than in this repository.
- Vulnerabilities in third-party MCP hosts that connect to the bundled server.
- Misconfiguration on the operator's machine, such as exporting `SDO_TOKEN` into an untrusted environment or passing `--insecure-http` to a non-local gateway.

## License

This project is licensed under **Apache-2.0**. Security fixes are released under the same license.
