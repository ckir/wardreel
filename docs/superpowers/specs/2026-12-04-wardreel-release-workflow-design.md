# wardreel Release Workflow Design

**Status:** Approved design (brainstorming complete)  
**Target repository:** `github.com/ckir/wardreel`  
**Binary / entrypoint:** `cmd/wardreel` (foreground CLI + embedded web UI)

---

## 1. Understanding Summary

- **What is being built:** An automated GitHub Actions release workflow triggered by `v*` semver tags (e.g. `v0.1.0`, `v0.1.0-rc.1`) plus manual `workflow_dispatch` dry-runs, gated on the full 3-OS test suite, producing a **Draft GitHub Release** containing:
  - Standalone archives across 6 targets: `{linux, darwin, windows} × {amd64, arm64}` (`.tar.gz` for Linux/macOS, `.zip` for Windows).
  - Linux CLI-only `.deb` and `.rpm` packages (`amd64`, `arm64`).
  - Unsigned Windows CLI-only `.msi` installers (`amd64`, `arm64`) built with WiX Toolset v5.
  - A unified `checksums.txt` (SHA-256) covering all 12 release files.
  - Ready-to-submit Winget YAML manifests (`wardreel_<VERSION>_winget_manifests.zip`) attached to the Draft release for manual submission to `microsoft/winget-pkgs` after publishing.
- **Why it exists:** Turn tagged commits on `main` into repeatable, verified, ready-to-install releases across Windows, Linux, and macOS without manual cross-compilation or packaging.
- **Who it is for:** Self-hosters and operators installing `wardreel`, and the repository maintainer reviewing and publishing Draft releases.
- **Key constraints:**
  - Pure-Go cross-compilation (`CGO_ENABLED=0`, Go 1.26 from `go.mod`) producing a single self-contained binary with embedded static web assets (`internal/webui`).
  - FFmpeg is never bundled or downloaded (core design spec Section 11); users install FFmpeg separately.
  - `LICENSE` (PolyForm Noncommercial License 1.0.0, including its `Required Notice:` line) and `README.md` must be packaged in every archive and OS installer, with `PolyForm-Noncommercial-1.0.0` license metadata.
  - Zero external repository dependencies or PAT secrets required; uses only GitHub's built-in `GITHUB_TOKEN`.
- **Explicit non-goals:**
  - No Docker / OCI container images or GHCR publishing.
  - No Homebrew tap or Scoop bucket repositories.
  - No automated pull requests to `microsoft/winget-pkgs`.
  - No binary/installer code signing, Apple notarization, SBOM generation, or cosign/artifact provenance attestations in this phase.
  - No OS background-service integration (`systemd` unit files or Windows Services); packages install the foreground `wardreel` CLI onto `PATH`.

---

## 2. Assumptions & Non-Functional Requirements

- **CLI version output:** Adding a `wardreel version` subcommand (and `-version` / `--version` handling) in `cmd/wardreel/main.go` using injected `version`, `commit`, and `date` `-ldflags` variables is accepted so release builds can be smoke-tested and operators can inspect installed versions.
- **Security & permissions:** Least-privilege GitHub Actions job permissions (`contents: read` on test and build jobs; `contents: write` only on the publish job); standard GitHub-hosted runners only; zero third-party secrets. Tooling downloaded during builds (`nfpm`, WiX v5) uses pinned versions.
- **Reliability & reproducibility:** Tag publishing is gated on the full cross-OS test matrix (reusing `.github/workflows/ci.yml`: `gofmt`, `go vet`, full `go test ./... -count=1 -v` with zero skipped tests, and Linux `-race`). Builds pass `-trimpath` and `-ldflags "-s -w ..."`. Built binaries, `.deb`, and `.msi` packages are smoke-tested prior to release creation.
- **Performance / scale:** Infrequent manual semver releases; total workflow duration under ~15–20 minutes on GitHub-hosted runners is acceptable.
- **Pre-release semantics:** Semver tags containing a hyphen (such as `v0.1.0-rc.1`) still create a Draft GitHub Release, with GitHub's `--prerelease` flag enabled.
- **Unsigned distribution:** Windows `.msi`/`.exe` and macOS binaries are initially unsigned; `README.md` will note expected SmartScreen / Gatekeeper prompts and SHA-256 verification.
- **Maintenance:** Single maintainer; prioritize minimal config surface, pinned standard tooling, and zero external paid services.

---

## 3. Decision Log

| # | Decision | Alternatives Considered | Rationale |
|---|---|---|---|
| 1 | **Native GitHub Actions + `nfpm` + WiX v5 + `gh release`** | GoReleaser OSS + custom Windows/Winget glue; custom Go CLI (`tools/release`) | GoReleaser OSS lacks `.msi` support (Pro-only) and pushes Winget PRs instead of attaching Draft manifests; native Actions avoids splitting `checksums.txt`, keeps `go.mod` free of packaging deps, and stays simple to maintain. |
| 2 | **Make `.github/workflows/ci.yml` reusable via `workflow_call`** | Copy-pasting the 3-OS test matrix into `release.yml` | Single source of truth for FFmpeg setup, `gofmt`, `go vet`, no-skip check, and Linux `-race`. |
| 3 | **Cross-compile Windows `.exe` once in `build-unix` and pass to `build-windows-msi`** | Building `windows/amd64` and `windows/arm64` separately on `windows-latest` | Guarantees the `wardreel.exe` inside `.zip` and `.msi` is byte-for-byte identical, and avoids redundant Go compilation. |
| 4 | **Declare `recommends: [ffmpeg]` in `packaging/nfpm.yaml` (never hard `depends`)** | Hard package dependency on `ffmpeg` | Matches core spec Section 11: FFmpeg is optional/user-installed, not required for continuous recording or live view, and package naming varies across Linux distros. |
| 5 | **Strip `-prerelease` suffix for MSI `ProductVersion` + `AllowSameVersionUpgrades="yes"`** | Passing raw semver strings to WiX | Windows Installer enforces numeric `Major.Minor.Patch[.Build]` `ProductVersion`; stripping `-rc.1` prevents WiX failures on pre-releases while preserving full semver in filenames, display names, and CLI `version`. |
| 6 | **Validate generated Winget YAML directly in Python/PowerShell** | Running `winget validate` on Windows runners | `winget.exe` (Desktop App Installer) is not consistently present on Windows Server GitHub runners; validating YAML schema, URLs, GUIDs, and SHA-256 against `checksums.txt` is deterministic. |
| 7 | **Block mutation of published releases; `--clobber` only existing Drafts** | Blind `gh release create` or always overwriting releases | Prevents accidental overwrite of published binaries while making failed/re-run Draft builds cleanly retryable. |
| 8 | **Include `workflow_dispatch` with `dry_run` mode** | Tag-only triggering | Allows end-to-end validation of cross-compilation, `.deb`/`.rpm`/`.msi` smoke installs, and Winget manifests on `main` before tagging `v0.1.0`. |

---

## 4. Final Design

### 4.1 Architecture, Triggering & CLI Versioning

#### Workflow Graph
1. **`.github/workflows/ci.yml`** adds `workflow_call:` alongside existing `push:` and `pull_request:` triggers, keeping the 3-OS (`ubuntu-latest`, `windows-latest`, `macos-latest`) FFmpeg + `gofmt` + `go vet` + zero-skip `go test` + Linux `-race` suite unchanged.
2. **`.github/workflows/release.yml`** configures:
   - **Triggers:**
     - `push.tags`: `v[0-9]+.[0-9]+.[0-9]+` and `v[0-9]+.[0-9]+.[0-9]+-*`
     - `workflow_dispatch`: optional boolean `dry_run` (default `true` when manually dispatched, always `false` on tag push) and optional `tag` override for dry-runs (defaulting to `0.0.0-dryrun` / ref SHA when omitted).
   - **Concurrency:** `group: release-${{ github.ref }}`, `cancel-in-progress: false`.
   - **Jobs:**
     1. **`prepare`** (`ubuntu-latest`, `permissions: contents: read`): validates strict tag format (`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$`), computes normalized outputs: `tag` (`v0.1.0`), `version` (`0.1.0`), `msi_version` (`0.1.0` with pre-release stripped), `prerelease` (`true`/`false`), `commit` (`github.sha`), `date` (UTC RFC3339).
     2. **`test`** (`uses: ./.github/workflows/ci.yml`, `needs: prepare`): full 3-OS test gate.
     3. **`build-unix`** (`ubuntu-latest`, `needs: [prepare, test]`, `permissions: contents: read`): cross-compiles all 6 targets, builds 6 archives + 4 `.deb`/`.rpm` packages, runs Linux smoke tests, uploads `unix-packages` and `windows-binaries` artifacts.
     4. **`build-windows-msi`** (`windows-latest`, `needs: [prepare, build-unix]`, `permissions: contents: read`): downloads `windows-binaries`, builds `amd64` and `arm64` `.msi` installers with WiX v5, extracts MSI `ProductCode` GUIDs, runs silent `.msi` install/uninstall smoke test, uploads `windows-msi` artifact.
     5. **`publish`** (`ubuntu-latest`, `needs: [prepare, build-unix, build-windows-msi]`, `permissions: contents: write`): downloads `unix-packages` and `windows-msi` into `dist/`, builds unified `checksums.txt`, generates and validates Winget manifests (`wardreel_<VERSION>_winget_manifests.zip`), and either uploads `dist/` as a workflow artifact (`dry_run: true`) or creates/updates the **Draft GitHub Release**.

#### CLI Versioning (`cmd/wardreel/main.go`)
- Package-level variables:
  - `var version = "dev"`
  - `var commit = "none"`
  - `var date = "unknown"`
- Add `version` subcommand plus top-level `-version` / `--version` flags printing:
  `wardreel <version> (<commit>, <date>)` to `stdout` (or the provided output writer in testable `run`) and exiting `0`.
- Keep `/api/v1/system` `Version` populated from `version` (bare semver e.g. `0.1.0` without leading `v`).
- Document `wardreel version` in `usage` and update `README.md`.

---

### 4.2 Cross-Compilation, Archives & Linux Packaging

#### Go Build Matrix (6 Targets)
Built in `build-unix` with Go version read from `go.mod` (`actions/setup-go@v5`):

| `GOOS` | `GOARCH` | Binary Name | Archive Name |
|---|---|---|---|
| `linux` | `amd64` | `wardreel` | `wardreel_<VERSION>_linux_amd64.tar.gz` |
| `linux` | `arm64` | `wardreel` | `wardreel_<VERSION>_linux_arm64.tar.gz` |
| `darwin` | `amd64` | `wardreel` | `wardreel_<VERSION>_darwin_amd64.tar.gz` |
| `darwin` | `arm64` | `wardreel` | `wardreel_<VERSION>_darwin_arm64.tar.gz` |
| `windows` | `amd64` | `wardreel.exe` | `wardreel_<VERSION>_windows_amd64.zip` |
| `windows` | `arm64` | `wardreel.exe` | `wardreel_<VERSION>_windows_arm64.zip` |

Build flags for every target:
```bash
CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build \
  -trimpath \
  -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE}" \
  -o "$out" ./cmd/wardreel
```

Archive contents (nested under directory `wardreel_<VERSION>_<os>_<arch>/`):
- `wardreel` or `wardreel.exe`
- `LICENSE`
- `README.md`

#### Linux `.deb` & `.rpm` (`packaging/nfpm.yaml`)
- `nfpm` is installed at a pinned release version in `build-unix` and invoked with environment variables (`VERSION`, `BINARY_PATH`, `ARCH`) to produce:
  - `wardreel_<VERSION>_linux_amd64.deb`
  - `wardreel_<VERSION>_linux_arm64.deb`
  - `wardreel_<VERSION>_linux_amd64.rpm`
  - `wardreel_<VERSION>_linux_arm64.rpm`
- Package metadata & contents:
  - `name`: `wardreel`
  - `arch`: mapped by `nfpm` (`amd64` -> `amd64`/`x86_64`, `arm64` -> `arm64`/`aarch64`)
  - `version`: `${VERSION}` (`nfpm` converts semver pre-releases such as `0.1.0-rc.1` to `0.1.0~rc.1` automatically)
  - `maintainer`: `wardreel contributors`
  - `description`: `Foreground network video recorder with motion detection, live view, and web UI`
  - `homepage`: `https://github.com/ckir/wardreel`
  - `license`: `PolyForm-Noncommercial-1.0.0`
  - `recommends`: `["ffmpeg"]`
  - Files installed:
    - `/usr/bin/wardreel` (`0755`)
    - `/usr/share/doc/wardreel/LICENSE` (`0644`)
    - `/usr/share/doc/wardreel/README.md` (`0644`)

---

### 4.3 Windows Packaging (`packaging/windows/wardreel.wxs`) & Winget Manifests

#### WiX v5 `.msi` Installer (`build-windows-msi`)
- Installs pinned WiX v5 CLI: `dotnet tool install --global wix --version 5.0.2`.
- Compiles `packaging/windows/wardreel.wxs` for `x64` (`amd64`) and `arm64` using the prebuilt `windows-binaries` `.exe` artifacts:
  - `wardreel_<VERSION>_windows_amd64.msi`
  - `wardreel_<VERSION>_windows_arm64.msi`
- MSI specification:
  - Fixed `UpgradeCode` GUID (generated once during implementation and committed in `wardreel.wxs`).
  - Auto-generated per-build `ProductCode` (`Product/@Id="*"`) with `<MajorUpgrade AllowSameVersionUpgrades="yes" DowngradeErrorMessage="A newer version of [ProductName] is already installed." />`.
  - Numeric `ProductVersion` (`Major.Minor.Patch`, pre-release stripped) while display name and registry/Apps & Features metadata reflect `wardreel`.
  - Per-machine scope (`Scope="perMachine"`), installing into `C:\Program Files\wardreel\`:
    - `wardreel.exe`
    - `LICENSE`
    - `README.md`
  - System `PATH` environment entry adding `[INSTALLFOLDER]` (`part="last"`, `action="set"`, `system="yes"`), removed automatically on uninstall.
- **ProductCode extraction:** Immediately after compiling each `.msi`, PowerShell opens the MSI database read-only via `New-Object -ComObject WindowsInstaller.Installer` (`OpenDatabase($msiPath, 0)`, querying `SELECT Value FROM Property WHERE Property = 'ProductCode'`) and writes JSON metadata (`msi-metadata-amd64.json`, `msi-metadata-arm64.json`) uploaded alongside the MSIs.

#### Winget Manifests (`packaging/winget/generate.py` or `.sh` + `.ps1`)
Generated in `publish` once `.msi` SHA-256 hashes are final:
- Packaged into `wardreel_<VERSION>_winget_manifests.zip` containing `manifests/c/ckir/wardreel/<VERSION>/`:
  1. `ckir.wardreel.yaml` (`PackageIdentifier: ckir.wardreel`, `PackageVersion: <VERSION>`, `DefaultLocale: en-US`, `ManifestType: version`, `ManifestVersion: 1.9.0`)
  2. `ckir.wardreel.installer.yaml` (`InstallerType: msi`, `Scope: machine`, `UpgradeBehavior: install`, `Commands: [wardreel]`, plus both `x64` and `arm64` entries referencing `https://github.com/ckir/wardreel/releases/download/v<VERSION>/wardreel_<VERSION>_windows_<arch>.msi`, exact `InstallerSha256`, `ProductCode`, and `AppsAndFeaturesEntries` with `UpgradeCode` and numeric `DisplayVersion` matching the MSI)
  3. `ckir.wardreel.locale.en-US.yaml` (`PackageName: wardreel`, `Publisher: ckir`, `License: PolyForm Noncommercial License 1.0.0`, `LicenseUrl: https://github.com/ckir/wardreel/blob/v<VERSION>/LICENSE`, `PackageUrl: https://github.com/ckir/wardreel`, `ReleaseNotesUrl: https://github.com/ckir/wardreel/releases/tag/v<VERSION>`, `ShortDescription`, `Tags`)
- Note: Winget manifest submission happens manually after the maintainer clicks **Publish release** on the Draft (since `releases/download/v<VERSION>/...` URLs return 404 while a release remains a Draft).

---

### 4.4 Publishing, Error Handling & Verification Strategy

#### Checksums & Draft Release Logic
In `publish`:
1. Stage all 12 release deliverables in `dist/` (6 archives, 4 `.deb`/`.rpm`, 2 `.msi`).
2. Generate sorted SHA-256 sums: `(cd dist && sha256sum * > checksums.txt && sha256sum -c checksums.txt)`.
3. Generate Winget manifests from `dist/checksums.txt` and MSI metadata JSON files, validate YAML structure/fields/hashes, and zip into `dist/wardreel_<VERSION>_winget_manifests.zip`.
4. If `dry_run == true`: upload `dist/` as a retention-bounded GitHub Actions artifact (`release-dryrun-<VERSION>`) and exit `0`.
5. Otherwise, query existing release state via `gh release view "${TAG}" --json isDraft`:
   - If command succeeds and `.isDraft == false`: fail immediately with a clear error (`Refusing to overwrite an already-published release`).
   - If command succeeds and `.isDraft == true`: update release metadata (`gh release edit`) and upload assets with `gh release upload "${TAG}" dist/* --clobber`.
   - If no release exists yet: run `gh release create "${TAG}" dist/* --draft --title "wardreel ${TAG}" --generate-notes` (adding `--prerelease` when `PRERELEASE == "true"`).

#### Testing & Smoke Verification
- **Unit tests (`cmd/wardreel/main_test.go`):**
  - Test `wardreel version`, `-version`, `--version` exit `0` and output `wardreel <version> (<commit>, <date>)`.
- **Pipeline smoke tests (run before `publish`):**
  - **Linux (`build-unix`):**
    - Run `wardreel version` on `linux/amd64` and verify output contains `<VERSION>` and short/full `<COMMIT>`.
    - List archive contents (`tar -tzf`, `unzip -l`) and assert presence of binary, `LICENSE`, and `README.md`.
    - Install `wardreel_<VERSION>_linux_amd64.deb` via `sudo dpkg -i`, verify `/usr/bin/wardreel version` succeeds and `/usr/share/doc/wardreel/LICENSE` exists (containing `Required Notice:`), then run `sudo dpkg -r wardreel`.
  - **Windows (`build-windows-msi`):**
    - Run `wardreel.exe version` for `amd64` and verify output contains `<VERSION>`.
    - Silently install `wardreel_<VERSION>_windows_amd64.msi` via `msiexec /i ... /qn /l*v install.log`, verify exit code `0`, `C:\Program Files\wardreel\wardreel.exe version`, and `C:\Program Files\wardreel\LICENSE`, then silently uninstall via `msiexec /x ... /qn /l*v uninstall.log` and confirm `C:\Program Files\wardreel\wardreel.exe` is removed.
  - **Winget generator check (`publish`):**
    - Validate generated YAML syntax (`PyYAML`), assert both `x64` and `arm64` entries have valid GUID `ProductCode`s, exact SHA-256 match against `checksums.txt`, expected HTTPS download URLs, and PolyForm license fields.
- **Local pre-commit validation (`README.md` & packaging checks):**
  - Existing Go test suite (`gofmt`, `go vet`, `go test ./... -count=1`, `-race`) must pass after updating `cmd/wardreel`.

---

## 5. Key Risks & Mitigations

- **Unsigned Windows/macOS user warnings:** Windows SmartScreen and macOS Gatekeeper will warn on first launch of unsigned executables/installers. *Mitigation:* Document this explicitly in `README.md` alongside `checksums.txt` SHA-256 verification instructions; design keeps a clean seam to insert Windows `signtool` / macOS `codesign` steps later.
- **MSI `ProductVersion` limit on pre-releases:** Windows Installer rejects non-numeric versions like `0.1.0-rc.1`. *Mitigation:* Strip `-[...]` for MSI `ProductVersion` (`0.1.0`) while using `AllowSameVersionUpgrades="yes"` so upgrading from `0.1.0-rc.1` to `0.1.0` works cleanly.
- **Tooling drift (`nfpm`, WiX v5):** Unpinned `latest` downloads can break unexpectedly. *Mitigation:* Pin exact versions of `nfpm` and WiX (`5.0.2`) in `release.yml`.
- **Winget URL timing:** Manifest download URLs remain 404 until the maintainer publishes the Draft GitHub Release. *Mitigation:* Attach `wardreel_<VERSION>_winget_manifests.zip` to the Draft release and state clearly in release/docs instructions to submit to `microsoft/winget-pkgs` only after clicking Publish.

---

## 6. Planned File Map

| File | Action | Purpose |
|---|---|---|
| `cmd/wardreel/main.go` | Modify | Add `commit`, `date`, `version` subcommand / `-version` / `--version` flags |
| `cmd/wardreel/main_test.go` | Modify | Unit tests for `wardreel version` / `-version` / `--version` |
| `.github/workflows/ci.yml` | Modify | Enable `on: workflow_call` trigger |
| `.github/workflows/release.yml` | Create | Tag/dry-run validation, CI gate, 6-target build + `nfpm`, WiX MSI, checksums, Winget, Draft upload |
| `packaging/nfpm.yaml` | Create | `.deb` / `.rpm` CLI-only package definition (`recommends: [ffmpeg]`, PolyForm license + docs) |
| `packaging/windows/wardreel.wxs` | Create | WiX v5 `.msi` definition (`C:\Program Files\wardreel\`, `PATH`, `MajorUpgrade`) |
| `packaging/winget/generate.py` | Create | Deterministic generator + validator for the 3 Winget YAML manifests |
| `README.md` | Modify | Document binary/package install options, checksum verification, FFmpeg note, and `version` command |
