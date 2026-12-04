# wardreel Release Workflow Implementation Plan

> **For agentic workers:** REQUIRED: Use `superpowers:subagent-driven-development` (`implementer` -> Stage 1 `spec-reviewer` -> Stage 2 `code-reviewer`) per task, TDD first, one logical commit per task on `main`. Do NOT `git push`.

**Goal:** Implement the release pipeline defined in `docs/superpowers/specs/2026-12-04-wardreel-release-workflow-design.md`: CLI `version` metadata output, 6-target pure-Go archive builds, Linux `.deb`/`.rpm` via `nfpm`, Windows `.msi` via WiX v5, atomic `checksums.txt`, Winget YAML manifests, and Draft GitHub Release publishing gated by `ci.yml`.

---

### Task 1: CLI Version Output (`cmd/wardreel`)

**Files:**
- Modify: `cmd/wardreel/main.go`
- Modify: `cmd/wardreel/main_test.go`

- [ ] **Step 1: Write failing tests (`TestVersionCommand` in `cmd/wardreel/main_test.go`)**
  - Test `runWithOutput(ctx, []string{"version"}, &stdout, &stderr)`, `"-version"`, and `"--version"` exit `0` with `"wardreel <version> (<commit>, <date>)\n"` on `stdout` and empty `stderr`.
  - Test injected `version`, `commit`, `date` values (restored via `defer`) and reject extra args (`[]string{"version", "extra"}`) with exit `2` and usage on `stderr`.
- [ ] **Step 2: Run test to verify failure:** `go test ./cmd/wardreel -v -run TestVersionCommand`
- [ ] **Step 3: Implement in `cmd/wardreel/main.go`**
  - Add `var commit = "none"` and `var date = "unknown"` alongside `var version = "dev"`.
  - Add `runWithOutput(ctx context.Context, args []string, stdout, stderr io.Writer) int` called by `main()` (`os.Stdout`, `os.Stderr`), with `run(ctx, args, stderr)` delegating to `runWithOutput(ctx, args, stderr, stderr)`.
  - Handle `"version"`, `"-version"`, `"--version"` before the leading-`-` fallback to `runServe`; update `usage`.
- [ ] **Step 4: Verify:**
  `gofmt -w cmd/wardreel && gofmt -l cmd/wardreel`
  `go vet ./cmd/wardreel` (Windows, `linux/amd64`, `darwin/amd64`)
  `$env:CGO_ENABLED="1"; go test -race ./cmd/wardreel -v -count=1 -timeout 60s`
- [ ] **Step 5: Commit:** `git commit -m "Add wardreel version command and build metadata flags"`

---

### Task 2: Packaging Configs & Winget Generator (`packaging/`)

**Files:**
- Create: `packaging/winget/test_generate.py`
- Create: `packaging/nfpm.yaml`
- Create: `packaging/windows/wardreel.wxs`
- Create: `packaging/winget/generate.py`

- [ ] **Step 1: Write failing tests in `packaging/winget/test_generate.py`**
  - Test final (`0.1.0`) and pre-release (`0.1.0-rc.1`) Winget 1.9.0 manifest generation under `<out>/manifests/c/ckir/wardreel/<VERSION>/`, checksum matching, GUID/URL validation, `PolyForm Noncommercial License 1.0.0` metadata, and error handling on invalid inputs.
- [ ] **Step 2: Run test to verify failure:** `python -m unittest discover -s packaging/winget -v`
- [ ] **Step 3: Create packaging files**
  - `packaging/nfpm.yaml`: CLI-only `/usr/bin/wardreel` (`0755`), `/usr/share/doc/wardreel/{LICENSE,README.md}` (`0644`), `license: PolyForm-Noncommercial-1.0.0`, `recommends: [ffmpeg]`.
  - `packaging/windows/wardreel.wxs`: WiX v5 `<Package>` (`UpgradeCode="9D7A2F4E-5C8B-4A1E-B6D3-2E9F4C1A8B70"`, `Scope="perMachine"`, `MajorUpgrade AllowSameVersionUpgrades="yes"`, `ProgramFiles6432Folder\wardreel`, `wardreel.exe`, `LICENSE`, `README.md`, system `PATH`).
  - `packaging/winget/generate.py`: validates inputs/GUIDs/hashes, writes the 3 Winget 1.9.0 YAML manifests, and re-parses via `yaml.safe_load` to verify generated output.
- [ ] **Step 4: Verify:**
  `python -m unittest discover -s packaging/winget -v`
  Parse validation of `packaging/nfpm.yaml` and `packaging/windows/wardreel.wxs`.
- [ ] **Step 5: Commit:** `git commit -m "Add nfpm, WiX MSI, and Winget packaging configs"`

---

### Task 3: GitHub Actions Release Workflow, Reusable CI & README

**Files:**
- Modify: `.github/workflows/ci.yml`
- Create: `.github/workflows/release.yml`
- Modify: `README.md`

- [ ] **Step 1: Update `.github/workflows/ci.yml`** to add `workflow_call:`.
- [ ] **Step 2: Create `.github/workflows/release.yml`**
  - `prepare` -> `test` (`ci.yml`) -> parallel `build-unix` (6 targets `CGO_ENABLED=0`, 6 archives + `nfpm` v2.49.0 `.deb`/`.rpm` + Linux binary/`.deb` smoke test) & `build-windows-msi` (WiX `5.0.2` `x64`/`arm64` `.msi` + COM `ProductCode` extraction + silent `msiexec` install/uninstall smoke test) -> `publish` (unified `checksums.txt`, `winget/generate.py`, `dry_run` artifact or `gh release create --draft` with `--prerelease` for `v*-*`, published-release mutation guard, `--clobber` on existing Drafts).
- [ ] **Step 3: Update `README.md`** with prebuilt binary/package installation instructions, `checksums.txt` verification, separate FFmpeg note, unsigned Windows/macOS notice, and `wardreel version`.
- [ ] **Step 4: Verify:** YAML validation + workflow injection audit (`${{ inputs.* }}` via `env:` only).
- [ ] **Step 5: Commit:** `git commit -m "Add GitHub Actions release workflow and install documentation"`

---

### Task 4: Final Review & Full Local Verification
- [ ] **Step 1:** Full code review across `ce5c0fa..HEAD`, resolving any Critical or Required issues.
- [ ] **Step 2:** Run `gofmt -l .`, `go vet ./...` (Windows, `linux/amd64`, `darwin/amd64`), `python -m unittest discover -s packaging/winget -v`, YAML/XML checks, `$env:CGO_ENABLED="1"; go test -race ./cmd/wardreel -v -count=1 -timeout 60s`, and `git status --short` (clean; do NOT push).
