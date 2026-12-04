import contextlib
import io
import json
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

import yaml

WINGET_DIR = Path(__file__).resolve().parent
if str(WINGET_DIR) not in sys.path:
    sys.path.insert(0, str(WINGET_DIR))

import generate  # type: ignore[import-not-found]

GENERATE_SCRIPT = WINGET_DIR / "generate.py"
UPGRADE_CODE = "{9D7A2F4E-5C8B-4A1E-B6D3-2E9F4C1A8B70}"
SHA256_AMD64 = "a" * 64
SHA256_ARM64 = "b" * 64
PRODUCT_CODE_AMD64 = "{11111111-2222-3333-4444-555555555555}"
PRODUCT_CODE_ARM64 = "{aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee}"
GUID_RE = re.compile(
    r"^\{[0-9A-F]{8}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{12}\}$"
)
HEX64_UPPER_RE = re.compile(r"^[0-9A-F]{64}$")


def _write_inputs(
    tmp: Path,
    version: str,
    *,
    include_amd64_checksum: bool = True,
    include_arm64_checksum: bool = True,
    checksum_amd64: str = SHA256_AMD64,
    checksum_arm64: str = SHA256_ARM64,
    amd64_meta: dict | None = None,
    arm64_meta: dict | None = None,
) -> tuple[Path, Path, Path]:
    lines = [
        f"{'0' * 64}  wardreel_{version}_linux_amd64.tar.gz",
    ]
    if include_amd64_checksum:
        lines.append(f"{checksum_amd64}  wardreel_{version}_windows_amd64.msi")
    if include_arm64_checksum:
        lines.append(f"{checksum_arm64}  wardreel_{version}_windows_arm64.msi")

    checksums_path = tmp / "checksums.txt"
    checksums_path.write_text("\n".join(lines) + "\n", encoding="utf-8")

    if amd64_meta is None:
        amd64_meta = {
            "arch": "amd64",
            "product_code": PRODUCT_CODE_AMD64,
            "upgrade_code": UPGRADE_CODE,
        }
    if arm64_meta is None:
        arm64_meta = {
            "arch": "arm64",
            "product_code": PRODUCT_CODE_ARM64,
            "upgrade_code": UPGRADE_CODE.lower(),
        }

    meta_amd64_path = tmp / "msi-metadata-amd64.json"
    meta_arm64_path = tmp / "msi-metadata-arm64.json"
    meta_amd64_path.write_text(json.dumps(amd64_meta), encoding="utf-8")
    meta_arm64_path.write_text(json.dumps(arm64_meta), encoding="utf-8")
    return checksums_path, meta_amd64_path, meta_arm64_path


class WingetGeneratorTests(unittest.TestCase):
    def _assert_manifests(
        self,
        out_dir: Path,
        *,
        version: str,
        tag: str,
        msi_version: str,
        repo: str = "ckir/wardreel",
    ) -> None:
        owner = repo.split("/", 1)[0]
        manifest_dir = out_dir / "manifests" / "c" / "ckir" / "wardreel" / version
        version_file = manifest_dir / "ckir.wardreel.yaml"
        installer_file = manifest_dir / "ckir.wardreel.installer.yaml"
        locale_file = manifest_dir / "ckir.wardreel.locale.en-US.yaml"

        self.assertTrue(version_file.is_file(), f"missing {version_file}")
        self.assertTrue(installer_file.is_file(), f"missing {installer_file}")
        self.assertTrue(locale_file.is_file(), f"missing {locale_file}")

        version_text = version_file.read_text(encoding="utf-8")
        installer_text = installer_file.read_text(encoding="utf-8")
        locale_text = locale_file.read_text(encoding="utf-8")

        self.assertIn("yaml-language-server: $schema=", version_text.splitlines()[0])
        self.assertIn("yaml-language-server: $schema=", installer_text.splitlines()[0])
        self.assertIn("yaml-language-server: $schema=", locale_text.splitlines()[0])

        version_doc = yaml.safe_load(version_text)
        self.assertEqual(
            version_doc,
            {
                "PackageIdentifier": "ckir.wardreel",
                "PackageVersion": version,
                "DefaultLocale": "en-US",
                "ManifestType": "version",
                "ManifestVersion": "1.9.0",
            },
        )

        installer_doc = yaml.safe_load(installer_text)
        self.assertEqual(installer_doc["PackageIdentifier"], "ckir.wardreel")
        self.assertEqual(installer_doc["PackageVersion"], version)
        self.assertEqual(installer_doc["InstallerType"], "msi")
        self.assertEqual(installer_doc["Scope"], "machine")
        self.assertEqual(installer_doc["UpgradeBehavior"], "install")
        self.assertEqual(installer_doc["Commands"], ["wardreel"])
        self.assertEqual(installer_doc["ManifestType"], "installer")
        self.assertEqual(installer_doc["ManifestVersion"], "1.9.0")

        installers = installer_doc["Installers"]
        self.assertEqual(len(installers), 2)
        by_arch = {entry["Architecture"]: entry for entry in installers}
        self.assertEqual(set(by_arch.keys()), {"x64", "arm64"})

        expected_cases = [
            ("x64", "amd64", SHA256_AMD64.upper(), PRODUCT_CODE_AMD64.upper()),
            ("arm64", "arm64", SHA256_ARM64.upper(), PRODUCT_CODE_ARM64.upper()),
        ]
        for winget_arch, file_arch, expected_sha, expected_product_code in expected_cases:
            entry = by_arch[winget_arch]
            self.assertEqual(
                entry["InstallerUrl"],
                f"https://github.com/{repo}/releases/download/{tag}/wardreel_{version}_windows_{file_arch}.msi",
            )
            self.assertRegex(entry["InstallerSha256"], HEX64_UPPER_RE)
            self.assertEqual(entry["InstallerSha256"], expected_sha)
            self.assertRegex(entry["ProductCode"], GUID_RE)
            self.assertEqual(entry["ProductCode"], expected_product_code)

            aaf = entry["AppsAndFeaturesEntries"]
            self.assertEqual(len(aaf), 1)
            self.assertEqual(
                aaf[0],
                {
                    "DisplayName": "wardreel",
                    "Publisher": "ckir",
                    "DisplayVersion": msi_version,
                    "ProductCode": expected_product_code,
                    "UpgradeCode": UPGRADE_CODE.upper(),
                },
            )

        locale_doc = yaml.safe_load(locale_text)
        self.assertEqual(locale_doc["PackageIdentifier"], "ckir.wardreel")
        self.assertEqual(locale_doc["PackageVersion"], version)
        self.assertEqual(locale_doc["PackageLocale"], "en-US")
        self.assertEqual(locale_doc["PackageName"], "wardreel")
        self.assertEqual(locale_doc["Publisher"], "ckir")
        self.assertEqual(locale_doc["PublisherUrl"], f"https://github.com/{owner}")
        self.assertEqual(locale_doc["License"], "PolyForm Noncommercial License 1.0.0")
        self.assertEqual(
            locale_doc["LicenseUrl"],
            f"https://github.com/{repo}/blob/{tag}/LICENSE",
        )
        self.assertEqual(locale_doc["PackageUrl"], f"https://github.com/{repo}")
        self.assertEqual(
            locale_doc["Copyright"],
            "Copyright (c) 2026 wardreel contributors",
        )
        self.assertEqual(
            locale_doc["ReleaseNotesUrl"],
            f"https://github.com/{repo}/releases/tag/{tag}",
        )
        self.assertIsInstance(locale_doc["ShortDescription"], str)
        self.assertTrue(locale_doc["ShortDescription"].strip())
        self.assertIsInstance(locale_doc["Tags"], list)
        self.assertGreater(len(locale_doc["Tags"]), 0)
        self.assertEqual(locale_doc["ManifestType"], "defaultLocale")
        self.assertEqual(locale_doc["ManifestVersion"], "1.9.0")

    def test_generate_final_release_direct(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            tmp = Path(tmpdir)
            checksums, meta_amd64, meta_arm64 = _write_inputs(tmp, "0.1.0")
            out_dir = tmp / "out"

            result_dir = generate.generate(
                version="0.1.0",
                tag="v0.1.0",
                msi_version="0.1.0",
                upgrade_code=UPGRADE_CODE.lower(),
                checksums_path=checksums,
                metadata_amd64_path=meta_amd64,
                metadata_arm64_path=meta_arm64,
                out_dir=out_dir,
            )
            self.assertEqual(
                result_dir,
                out_dir / "manifests" / "c" / "ckir" / "wardreel" / "0.1.0",
            )
            self._assert_manifests(
                out_dir, version="0.1.0", tag="v0.1.0", msi_version="0.1.0"
            )

    def test_generate_prerelease_via_cli_subprocess(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            tmp = Path(tmpdir)
            checksums, meta_amd64, meta_arm64 = _write_inputs(tmp, "0.1.0-rc.1")
            out_dir = tmp / "out"

            proc = subprocess.run(
                [
                    sys.executable,
                    str(GENERATE_SCRIPT),
                    "--version",
                    "0.1.0-rc.1",
                    "--tag",
                    "v0.1.0-rc.1",
                    "--msi-version",
                    "0.1.0",
                    "--upgrade-code",
                    UPGRADE_CODE,
                    "--checksums",
                    str(checksums),
                    "--metadata-amd64",
                    str(meta_amd64),
                    "--metadata-arm64",
                    str(meta_arm64),
                    "--out-dir",
                    str(out_dir),
                ],
                capture_output=True,
                text=True,
            )
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            self._assert_manifests(
                out_dir,
                version="0.1.0-rc.1",
                tag="v0.1.0-rc.1",
                msi_version="0.1.0",
            )

    def test_error_missing_msi_checksum(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            tmp = Path(tmpdir)
            checksums, meta_amd64, meta_arm64 = _write_inputs(
                tmp, "0.1.0", include_arm64_checksum=False
            )
            out_dir = tmp / "out"

            with self.assertRaises(ValueError):
                generate.generate(
                    version="0.1.0",
                    tag="v0.1.0",
                    msi_version="0.1.0",
                    upgrade_code=UPGRADE_CODE,
                    checksums_path=checksums,
                    metadata_amd64_path=meta_amd64,
                    metadata_arm64_path=meta_arm64,
                    out_dir=out_dir,
                )

            stderr_buf = io.StringIO()
            with contextlib.redirect_stderr(stderr_buf):
                rc = generate.main(
                    [
                        "--version",
                        "0.1.0",
                        "--tag",
                        "v0.1.0",
                        "--msi-version",
                        "0.1.0",
                        "--upgrade-code",
                        UPGRADE_CODE,
                        "--checksums",
                        str(checksums),
                        "--metadata-amd64",
                        str(meta_amd64),
                        "--metadata-arm64",
                        str(meta_arm64),
                        "--out-dir",
                        str(out_dir),
                    ]
                )
            self.assertNotEqual(rc, 0)
            self.assertIn("missing MSI checksum", stderr_buf.getvalue())

    def test_error_malformed_checksum_line(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            tmp = Path(tmpdir)
            checksums, meta_amd64, meta_arm64 = _write_inputs(
                tmp, "0.1.0", checksum_amd64="deadbeef"
            )
            with self.assertRaises(ValueError):
                generate.generate(
                    version="0.1.0",
                    tag="v0.1.0",
                    msi_version="0.1.0",
                    upgrade_code=UPGRADE_CODE,
                    checksums_path=checksums,
                    metadata_amd64_path=meta_amd64,
                    metadata_arm64_path=meta_arm64,
                    out_dir=tmp / "out",
                )

    def test_error_invalid_product_code_and_mismatched_upgrade_code(self) -> None:
        bad_cases = [
            # Unbraced ProductCode
            {
                "amd64_meta": {
                    "arch": "amd64",
                    "product_code": "11111111-2222-3333-4444-555555555555",
                    "upgrade_code": UPGRADE_CODE,
                }
            },
            # Malformed ProductCode
            {
                "arm64_meta": {
                    "arch": "arm64",
                    "product_code": "{not-a-guid}",
                    "upgrade_code": UPGRADE_CODE,
                }
            },
            # Mismatched UpgradeCode in metadata
            {
                "amd64_meta": {
                    "arch": "amd64",
                    "product_code": PRODUCT_CODE_AMD64,
                    "upgrade_code": "{00000000-0000-0000-0000-000000000000}",
                }
            },
            # Mismatched arch in metadata
            {
                "amd64_meta": {
                    "arch": "arm64",
                    "product_code": PRODUCT_CODE_AMD64,
                    "upgrade_code": UPGRADE_CODE,
                }
            },
        ]

        for idx, kwargs in enumerate(bad_cases):
            with self.subTest(case=idx), tempfile.TemporaryDirectory() as tmpdir:
                tmp = Path(tmpdir)
                checksums, meta_amd64, meta_arm64 = _write_inputs(
                    tmp, "0.1.0", **kwargs
                )
                with self.assertRaises(ValueError):
                    generate.generate(
                        version="0.1.0",
                        tag="v0.1.0",
                        msi_version="0.1.0",
                        upgrade_code=UPGRADE_CODE,
                        checksums_path=checksums,
                        metadata_amd64_path=meta_amd64,
                        metadata_arm64_path=meta_arm64,
                        out_dir=tmp / "out",
                    )

    def test_error_invalid_version_tag_msi_version_and_repo(self) -> None:
        invalid_inputs = [
            # version with leading v
            ("v0.1.0", "vv0.1.0", "0.1.0", UPGRADE_CODE, "ckir/wardreel"),
            # tag without leading v
            ("0.1.0", "0.1.0", "0.1.0", UPGRADE_CODE, "ckir/wardreel"),
            # tag != v + version
            ("0.1.0", "v0.2.0", "0.1.0", UPGRADE_CODE, "ckir/wardreel"),
            # msi_version with prerelease suffix
            ("0.1.0-rc.1", "v0.1.0-rc.1", "0.1.0-rc.1", UPGRADE_CODE, "ckir/wardreel"),
            # msi_version mismatch against base version
            ("0.1.0-rc.1", "v0.1.0-rc.1", "0.2.0", UPGRADE_CODE, "ckir/wardreel"),
            # MSI version limits (Major <= 255, Minor <= 255, Patch <= 65535)
            ("256.0.0", "v256.0.0", "256.0.0", UPGRADE_CODE, "ckir/wardreel"),
            ("0.256.0", "v0.256.0", "0.256.0", UPGRADE_CODE, "ckir/wardreel"),
            ("0.0.65536", "v0.0.65536", "0.0.65536", UPGRADE_CODE, "ckir/wardreel"),
            # invalid upgrade_code (no braces)
            ("0.1.0", "v0.1.0", "0.1.0", "9D7A2F4E-5C8B-4A1E-B6D3-2E9F4C1A8B70", "ckir/wardreel"),
            # invalid repo format and dot segments
            ("0.1.0", "v0.1.0", "0.1.0", UPGRADE_CODE, "not-a-repo"),
            ("0.1.0", "v0.1.0", "0.1.0", UPGRADE_CODE, "./wardreel"),
            ("0.1.0", "v0.1.0", "0.1.0", UPGRADE_CODE, "ckir/.."),
        ]

        for version, tag, msi_version, upgrade_code, repo in invalid_inputs:
            with self.subTest(
                version=version, tag=tag, msi_version=msi_version, repo=repo
            ), tempfile.TemporaryDirectory() as tmpdir:
                tmp = Path(tmpdir)
                checksums, meta_amd64, meta_arm64 = _write_inputs(
                    tmp, version.lstrip("v")
                )
                with self.assertRaises(ValueError):
                    generate.generate(
                        version=version,
                        tag=tag,
                        msi_version=msi_version,
                        upgrade_code=upgrade_code,
                        checksums_path=checksums,
                        metadata_amd64_path=meta_amd64,
                        metadata_arm64_path=meta_arm64,
                        out_dir=tmp / "out",
                        repo=repo,
                    )

    def test_generate_repo_override(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            tmp = Path(tmpdir)
            checksums, meta_amd64, meta_arm64 = _write_inputs(tmp, "0.1.0")
            out_dir = tmp / "out"

            generate.generate(
                version="0.1.0",
                tag="v0.1.0",
                msi_version="0.1.0",
                upgrade_code=UPGRADE_CODE,
                checksums_path=checksums,
                metadata_amd64_path=meta_amd64,
                metadata_arm64_path=meta_arm64,
                out_dir=out_dir,
                repo="other-org/wardreel-mirror",
            )
            self._assert_manifests(
                out_dir,
                version="0.1.0",
                tag="v0.1.0",
                msi_version="0.1.0",
                repo="other-org/wardreel-mirror",
            )

    def test_checksums_bom_and_binary_prefix_and_errors(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            tmp = Path(tmpdir)
            _, meta_amd64, meta_arm64 = _write_inputs(tmp, "0.1.0")
            out_dir = tmp / "out"

            bom_checksums = tmp / "bom_checksums.txt"
            bom_checksums.write_text(
                "\ufeff"
                f"{SHA256_AMD64} *wardreel_0.1.0_windows_amd64.msi\n"
                f"{SHA256_ARM64}  *wardreel_0.1.0_windows_arm64.msi\n",
                encoding="utf-8",
            )
            generate.generate(
                version="0.1.0",
                tag="v0.1.0",
                msi_version="0.1.0",
                upgrade_code=UPGRADE_CODE,
                checksums_path=bom_checksums,
                metadata_amd64_path=meta_amd64,
                metadata_arm64_path=meta_arm64,
                out_dir=out_dir,
            )
            self._assert_manifests(
                out_dir, version="0.1.0", tag="v0.1.0", msi_version="0.1.0"
            )

            missing_checksums = tmp / "does_not_exist.txt"
            with self.assertRaises(ValueError):
                generate.generate(
                    version="0.1.0",
                    tag="v0.1.0",
                    msi_version="0.1.0",
                    upgrade_code=UPGRADE_CODE,
                    checksums_path=missing_checksums,
                    metadata_amd64_path=meta_amd64,
                    metadata_arm64_path=meta_arm64,
                    out_dir=out_dir,
                )

            conflicting_checksums = tmp / "conflicting_checksums.txt"
            conflicting_checksums.write_text(
                f"{SHA256_AMD64}  wardreel_0.1.0_windows_amd64.msi\n"
                f"{'c' * 64}  wardreel_0.1.0_windows_amd64.msi\n"
                f"{SHA256_ARM64}  wardreel_0.1.0_windows_arm64.msi\n",
                encoding="utf-8",
            )
            with self.assertRaises(ValueError):
                generate.generate(
                    version="0.1.0",
                    tag="v0.1.0",
                    msi_version="0.1.0",
                    upgrade_code=UPGRADE_CODE,
                    checksums_path=conflicting_checksums,
                    metadata_amd64_path=meta_amd64,
                    metadata_arm64_path=meta_arm64,
                    out_dir=out_dir,
                )

    def test_read_metadata_error_cases(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            tmp = Path(tmpdir)
            normalized_upgrade = UPGRADE_CODE.upper()

            with self.assertRaises(ValueError):
                generate._read_metadata(
                    tmp / "missing.json", "amd64", normalized_upgrade
                )

            bad_json = tmp / "bad.json"
            bad_json.write_text("{not json", encoding="utf-8")
            with self.assertRaises(json.JSONDecodeError):
                generate._read_metadata(bad_json, "amd64", normalized_upgrade)

            non_dict = tmp / "list.json"
            non_dict.write_text("[]", encoding="utf-8")
            with self.assertRaises(ValueError):
                generate._read_metadata(non_dict, "amd64", normalized_upgrade)

            for idx, payload in enumerate(
                [
                    # missing product_code
                    {"arch": "amd64", "upgrade_code": UPGRADE_CODE},
                    # missing arch
                    {"product_code": PRODUCT_CODE_AMD64, "upgrade_code": UPGRADE_CODE},
                    # missing upgrade_code
                    {"arch": "amd64", "product_code": PRODUCT_CODE_AMD64},
                    # invalid upgrade_code format
                    {
                        "arch": "amd64",
                        "product_code": PRODUCT_CODE_AMD64,
                        "upgrade_code": "not-a-guid",
                    },
                ]
            ):
                with self.subTest(case=idx):
                    path = tmp / f"meta_{idx}.json"
                    path.write_text(json.dumps(payload), encoding="utf-8")
                    with self.assertRaises(ValueError):
                        generate._read_metadata(path, "amd64", normalized_upgrade)

    def test_error_identical_product_codes_across_arches(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            tmp = Path(tmpdir)
            checksums, meta_amd64, meta_arm64 = _write_inputs(
                tmp,
                "0.1.0",
                amd64_meta={
                    "arch": "amd64",
                    "product_code": PRODUCT_CODE_AMD64,
                    "upgrade_code": UPGRADE_CODE,
                },
                arm64_meta={
                    "arch": "arm64",
                    "product_code": PRODUCT_CODE_AMD64.lower(),
                    "upgrade_code": UPGRADE_CODE,
                },
            )
            with self.assertRaises(ValueError):
                generate.generate(
                    version="0.1.0",
                    tag="v0.1.0",
                    msi_version="0.1.0",
                    upgrade_code=UPGRADE_CODE,
                    checksums_path=checksums,
                    metadata_amd64_path=meta_amd64,
                    metadata_arm64_path=meta_arm64,
                    out_dir=tmp / "out",
                )

    def test_cli_missing_args_exits_nonzero(self) -> None:
        proc = subprocess.run(
            [sys.executable, str(GENERATE_SCRIPT), "--version", "0.1.0"],
            capture_output=True,
            text=True,
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("required", proc.stderr)


if __name__ == "__main__":
    unittest.main()
