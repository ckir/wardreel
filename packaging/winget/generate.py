#!/usr/bin/env python3
"""Generate and validate Winget 1.9.0 manifests for wardreel."""

from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path
from typing import Any

import yaml

PACKAGE_IDENTIFIER = "ckir.wardreel"
PACKAGE_NAME = "wardreel"
PUBLISHER = "ckir"
MANIFEST_VERSION = "1.9.0"
DEFAULT_LOCALE = "en-US"
LICENSE_NAME = "PolyForm Noncommercial License 1.0.0"
COPYRIGHT = "Copyright (c) 2026 wardreel contributors"
SHORT_DESCRIPTION = (
    "Foreground network video recorder with motion detection, live view, and web UI"
)
TAGS = ["nvr", "rtsp", "camera", "video", "surveillance", "cli"]

SEMVER_RE = re.compile(
    r"^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)"
    r"(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$"
)
MSI_VERSION_RE = re.compile(r"^([0-9]+)\.([0-9]+)\.([0-9]+)$")
REPO_RE = re.compile(r"^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$")
GUID_RE = re.compile(
    r"^\{[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}\}$"
)
CHECKSUM_LINE_RE = re.compile(r"^([0-9A-Fa-f]{64})\s+\*?([^\s]+)$")
HEX64_UPPER_RE = re.compile(r"^[0-9A-F]{64}$")
GUID_UPPER_RE = re.compile(
    r"^\{[0-9A-F]{8}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{12}\}$"
)


def _validate_semver(version: str) -> str:
    match = SEMVER_RE.fullmatch(version)
    if not match:
        raise ValueError(
            f"invalid --version {version!r}: must be bare semver without leading 'v'"
        )
    return f"{match.group(1)}.{match.group(2)}.{match.group(3)}"


def _validate_tag(tag: str, version: str) -> None:
    expected = f"v{version}"
    if tag != expected:
        raise ValueError(f"invalid --tag {tag!r}: expected {expected!r}")


def _validate_msi_version(msi_version: str, base_version: str) -> None:
    match = MSI_VERSION_RE.fullmatch(msi_version)
    if not match:
        raise ValueError(
            f"invalid --msi-version {msi_version!r}: expected numeric Major.Minor.Patch"
        )
    major, minor, patch = (
        int(match.group(1)),
        int(match.group(2)),
        int(match.group(3)),
    )
    if major > 255 or minor > 255 or patch > 65535:
        raise ValueError(
            f"invalid --msi-version {msi_version!r}: Windows Installer requires Major<=255, Minor<=255, Patch<=65535"
        )
    if msi_version != base_version:
        raise ValueError(
            f"mismatched --msi-version {msi_version!r}: expected {base_version!r}"
        )


def _validate_repo(repo: str) -> str:
    if not REPO_RE.fullmatch(repo):
        raise ValueError(f"invalid --repo {repo!r}: expected owner/name")
    owner, name = repo.split("/", 1)
    if owner in {".", ".."} or name in {".", ".."}:
        raise ValueError(f"invalid --repo {repo!r}: dot segments are not allowed")
    return owner


def _normalize_guid(value: Any, label: str) -> str:
    if not isinstance(value, str) or not GUID_RE.fullmatch(value):
        raise ValueError(
            f"invalid {label} {value!r}: expected braced GUID {{XXXXXXXX-XXXX-XXXX-XXXX-XXXXXXXXXXXX}}"
        )
    return value.upper()


def _parse_checksums(checksums_path: Path, expected_files: list[str]) -> dict[str, str]:
    if not checksums_path.is_file():
        raise ValueError(f"checksums file not found: {checksums_path}")

    parsed: dict[str, str] = {}
    for line_no, raw_line in enumerate(
        checksums_path.read_text(encoding="utf-8-sig").splitlines(), start=1
    ):
        line = raw_line.strip()
        if not line:
            continue
        match = CHECKSUM_LINE_RE.fullmatch(line)
        if not match:
            raise ValueError(
                f"malformed checksum line {line_no} in {checksums_path}: {raw_line!r}"
            )
        digest = match.group(1).upper()
        filename = match.group(2)
        if filename in parsed and parsed[filename] != digest:
            raise ValueError(f"conflicting checksums for {filename}")
        parsed[filename] = digest

    missing = [name for name in expected_files if name not in parsed]
    if missing:
        raise ValueError(f"missing MSI checksum(s) in {checksums_path}: {', '.join(missing)}")

    return {name: parsed[name] for name in expected_files}


def _read_metadata(
    meta_path: Path, expected_arch: str, expected_upgrade_code: str
) -> str:
    if not meta_path.is_file():
        raise ValueError(f"metadata file not found: {meta_path}")

    data = json.loads(meta_path.read_text(encoding="utf-8"))
    if not isinstance(data, dict):
        raise ValueError(f"metadata in {meta_path} must be a JSON object")

    if data.get("arch") != expected_arch:
        raise ValueError(
            f"metadata arch mismatch in {meta_path}: got {data.get('arch')!r}, expected {expected_arch!r}"
        )

    if "upgrade_code" not in data:
        raise ValueError(
            f"missing upgrade_code in {meta_path}: expected {expected_upgrade_code}"
        )
    meta_upgrade = _normalize_guid(
        data["upgrade_code"], f"{expected_arch} metadata upgrade_code"
    )
    if meta_upgrade != expected_upgrade_code:
        raise ValueError(
            f"metadata upgrade_code mismatch in {meta_path}: "
            f"got {meta_upgrade}, expected {expected_upgrade_code}"
        )

    return _normalize_guid(data.get("product_code"), f"{expected_arch} product_code")


def _render_yaml(schema_url: str, payload: dict[str, Any]) -> str:
    body = yaml.safe_dump(
        payload,
        sort_keys=False,
        default_flow_style=False,
        allow_unicode=True,
    )
    return f"# yaml-language-server: $schema={schema_url}\n{body}"


def _validate_written_manifests(
    *,
    version_file: Path,
    installer_file: Path,
    locale_file: Path,
    version: str,
    tag: str,
    msi_version: str,
    upgrade_code: str,
    repo: str,
    owner: str,
    expected_installers: list[dict[str, str]],
) -> None:
    version_doc = yaml.safe_load(version_file.read_text(encoding="utf-8"))
    if not isinstance(version_doc, dict):
        raise ValueError("version manifest did not parse to a mapping")
    if (
        version_doc.get("PackageIdentifier") != PACKAGE_IDENTIFIER
        or version_doc.get("PackageVersion") != version
        or version_doc.get("DefaultLocale") != DEFAULT_LOCALE
        or version_doc.get("ManifestType") != "version"
        or version_doc.get("ManifestVersion") != MANIFEST_VERSION
    ):
        raise ValueError("version manifest failed post-write schema validation")

    installer_doc = yaml.safe_load(installer_file.read_text(encoding="utf-8"))
    if not isinstance(installer_doc, dict):
        raise ValueError("installer manifest did not parse to a mapping")
    if (
        installer_doc.get("PackageIdentifier") != PACKAGE_IDENTIFIER
        or installer_doc.get("PackageVersion") != version
        or installer_doc.get("InstallerType") != "msi"
        or installer_doc.get("Scope") != "machine"
        or installer_doc.get("UpgradeBehavior") != "install"
        or installer_doc.get("Commands") != ["wardreel"]
        or installer_doc.get("ManifestType") != "installer"
        or installer_doc.get("ManifestVersion") != MANIFEST_VERSION
    ):
        raise ValueError("installer manifest root fields failed post-write validation")

    installers = installer_doc.get("Installers")
    if not isinstance(installers, list) or len(installers) != len(expected_installers):
        raise ValueError("installer manifest Installers list has unexpected length")

    for actual, expected in zip(installers, expected_installers):
        if not isinstance(actual, dict):
            raise ValueError("installer entry must be a mapping")
        if (
            actual.get("Architecture") != expected["winget_arch"]
            or actual.get("InstallerUrl") != expected["url"]
            or actual.get("InstallerSha256") != expected["sha256"]
            or not HEX64_UPPER_RE.fullmatch(str(actual.get("InstallerSha256", "")))
            or actual.get("ProductCode") != expected["product_code"]
            or not GUID_UPPER_RE.fullmatch(str(actual.get("ProductCode", "")))
        ):
            raise ValueError("installer entry failed post-write validation")

        aaf = actual.get("AppsAndFeaturesEntries")
        if not isinstance(aaf, list) or len(aaf) != 1 or not isinstance(aaf[0], dict):
            raise ValueError("AppsAndFeaturesEntries failed post-write validation")
        if aaf[0] != {
            "DisplayName": PACKAGE_NAME,
            "Publisher": PUBLISHER,
            "DisplayVersion": msi_version,
            "ProductCode": expected["product_code"],
            "UpgradeCode": upgrade_code,
        }:
            raise ValueError("AppsAndFeaturesEntries content failed post-write validation")

    locale_doc = yaml.safe_load(locale_file.read_text(encoding="utf-8"))
    if not isinstance(locale_doc, dict):
        raise ValueError("locale manifest did not parse to a mapping")
    if (
        locale_doc.get("PackageIdentifier") != PACKAGE_IDENTIFIER
        or locale_doc.get("PackageVersion") != version
        or locale_doc.get("PackageLocale") != DEFAULT_LOCALE
        or locale_doc.get("PackageName") != PACKAGE_NAME
        or locale_doc.get("Publisher") != PUBLISHER
        or locale_doc.get("PublisherUrl") != f"https://github.com/{owner}"
        or locale_doc.get("License") != LICENSE_NAME
        or locale_doc.get("LicenseUrl") != f"https://github.com/{repo}/blob/{tag}/LICENSE"
        or locale_doc.get("PackageUrl") != f"https://github.com/{repo}"
        or locale_doc.get("Copyright") != COPYRIGHT
        or locale_doc.get("ReleaseNotesUrl") != f"https://github.com/{repo}/releases/tag/{tag}"
        or not isinstance(locale_doc.get("ShortDescription"), str)
        or not locale_doc["ShortDescription"].strip()
        or not isinstance(locale_doc.get("Tags"), list)
        or len(locale_doc["Tags"]) == 0
        or locale_doc.get("ManifestType") != "defaultLocale"
        or locale_doc.get("ManifestVersion") != MANIFEST_VERSION
    ):
        raise ValueError("locale manifest failed post-write validation")


def generate(
    version: str,
    tag: str,
    msi_version: str,
    upgrade_code: str,
    checksums_path: str | Path,
    metadata_amd64_path: str | Path,
    metadata_arm64_path: str | Path,
    out_dir: str | Path,
    repo: str = "ckir/wardreel",
) -> Path:
    """Validate inputs, generate Winget 1.9.0 YAML manifests, and verify output."""
    base_version = _validate_semver(version)
    _validate_tag(tag, version)
    _validate_msi_version(msi_version, base_version)
    owner = _validate_repo(repo)
    normalized_upgrade_code = _normalize_guid(upgrade_code, "--upgrade-code")

    amd64_filename = f"wardreel_{version}_windows_amd64.msi"
    arm64_filename = f"wardreel_{version}_windows_arm64.msi"
    checksums = _parse_checksums(
        Path(checksums_path), [amd64_filename, arm64_filename]
    )

    product_code_amd64 = _read_metadata(
        Path(metadata_amd64_path), "amd64", normalized_upgrade_code
    )
    product_code_arm64 = _read_metadata(
        Path(metadata_arm64_path), "arm64", normalized_upgrade_code
    )
    if product_code_amd64 == product_code_arm64:
        raise ValueError(
            f"amd64 and arm64 metadata must use distinct product_code GUIDs, got {product_code_amd64}"
        )

    arch_specs = [
        {
            "winget_arch": "x64",
            "filename": amd64_filename,
            "sha256": checksums[amd64_filename],
            "product_code": product_code_amd64,
            "url": f"https://github.com/{repo}/releases/download/{tag}/{amd64_filename}",
        },
        {
            "winget_arch": "arm64",
            "filename": arm64_filename,
            "sha256": checksums[arm64_filename],
            "product_code": product_code_arm64,
            "url": f"https://github.com/{repo}/releases/download/{tag}/{arm64_filename}",
        },
    ]

    manifest_dir = Path(out_dir) / "manifests" / "c" / "ckir" / "wardreel" / version
    manifest_dir.mkdir(parents=True, exist_ok=True)

    version_manifest = {
        "PackageIdentifier": PACKAGE_IDENTIFIER,
        "PackageVersion": version,
        "DefaultLocale": DEFAULT_LOCALE,
        "ManifestType": "version",
        "ManifestVersion": MANIFEST_VERSION,
    }

    installer_manifest = {
        "PackageIdentifier": PACKAGE_IDENTIFIER,
        "PackageVersion": version,
        "InstallerType": "msi",
        "Scope": "machine",
        "UpgradeBehavior": "install",
        "Commands": ["wardreel"],
        "Installers": [
            {
                "Architecture": spec["winget_arch"],
                "InstallerUrl": spec["url"],
                "InstallerSha256": spec["sha256"],
                "ProductCode": spec["product_code"],
                "AppsAndFeaturesEntries": [
                    {
                        "DisplayName": PACKAGE_NAME,
                        "Publisher": PUBLISHER,
                        "DisplayVersion": msi_version,
                        "ProductCode": spec["product_code"],
                        "UpgradeCode": normalized_upgrade_code,
                    }
                ],
            }
            for spec in arch_specs
        ],
        "ManifestType": "installer",
        "ManifestVersion": MANIFEST_VERSION,
    }

    locale_manifest = {
        "PackageIdentifier": PACKAGE_IDENTIFIER,
        "PackageVersion": version,
        "PackageLocale": DEFAULT_LOCALE,
        "Publisher": PUBLISHER,
        "PublisherUrl": f"https://github.com/{owner}",
        "PackageName": PACKAGE_NAME,
        "PackageUrl": f"https://github.com/{repo}",
        "License": LICENSE_NAME,
        "LicenseUrl": f"https://github.com/{repo}/blob/{tag}/LICENSE",
        "Copyright": COPYRIGHT,
        "ShortDescription": SHORT_DESCRIPTION,
        "Tags": list(TAGS),
        "ReleaseNotesUrl": f"https://github.com/{repo}/releases/tag/{tag}",
        "ManifestType": "defaultLocale",
        "ManifestVersion": MANIFEST_VERSION,
    }

    version_file = manifest_dir / f"{PACKAGE_IDENTIFIER}.yaml"
    installer_file = manifest_dir / f"{PACKAGE_IDENTIFIER}.installer.yaml"
    locale_file = manifest_dir / f"{PACKAGE_IDENTIFIER}.locale.{DEFAULT_LOCALE}.yaml"

    version_file.write_text(
        _render_yaml(
            f"https://aka.ms/winget-manifest.version.{MANIFEST_VERSION}.schema.json",
            version_manifest,
        ),
        encoding="utf-8",
    )
    installer_file.write_text(
        _render_yaml(
            f"https://aka.ms/winget-manifest.installer.{MANIFEST_VERSION}.schema.json",
            installer_manifest,
        ),
        encoding="utf-8",
    )
    locale_file.write_text(
        _render_yaml(
            f"https://aka.ms/winget-manifest.defaultLocale.{MANIFEST_VERSION}.schema.json",
            locale_manifest,
        ),
        encoding="utf-8",
    )

    _validate_written_manifests(
        version_file=version_file,
        installer_file=installer_file,
        locale_file=locale_file,
        version=version,
        tag=tag,
        msi_version=msi_version,
        upgrade_code=normalized_upgrade_code,
        repo=repo,
        owner=owner,
        expected_installers=arch_specs,
    )

    return manifest_dir


def _build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="Generate Winget 1.9.0 manifests for wardreel."
    )
    parser.add_argument("--version", required=True, help="Bare semver version (e.g. 0.1.0)")
    parser.add_argument("--tag", required=True, help="Git release tag (e.g. v0.1.0)")
    parser.add_argument(
        "--msi-version", required=True, help="Numeric Major.Minor.Patch MSI version"
    )
    parser.add_argument(
        "--upgrade-code",
        required=True,
        help="Braced MSI UpgradeCode GUID ({...})",
    )
    parser.add_argument(
        "--checksums", required=True, help="Path to checksums.txt file"
    )
    parser.add_argument(
        "--metadata-amd64", required=True, help="Path to amd64 MSI metadata JSON"
    )
    parser.add_argument(
        "--metadata-arm64", required=True, help="Path to arm64 MSI metadata JSON"
    )
    parser.add_argument(
        "--out-dir", required=True, help="Output directory root for manifests/"
    )
    parser.add_argument(
        "--repo",
        default="ckir/wardreel",
        help="GitHub owner/repo (default: ckir/wardreel)",
    )
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = _build_parser()
    args = parser.parse_args(argv)
    try:
        generate(
            version=args.version,
            tag=args.tag,
            msi_version=args.msi_version,
            upgrade_code=args.upgrade_code,
            checksums_path=args.checksums,
            metadata_amd64_path=args.metadata_amd64,
            metadata_arm64_path=args.metadata_arm64,
            out_dir=args.out_dir,
            repo=args.repo,
        )
    except (ValueError, OSError, json.JSONDecodeError, yaml.YAMLError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
