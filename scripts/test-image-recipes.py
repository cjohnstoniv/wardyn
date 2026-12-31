#!/usr/bin/env python3
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0

import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
import unittest.mock
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent / "lib"))
from image_downloads import instructions  # noqa: E402

ROOT = Path(__file__).resolve().parent.parent
STUB = r'''#!/usr/bin/python3
import json, os, pathlib, shutil, subprocess, sys
root = pathlib.Path(os.environ['RECIPE_FIXTURE'])
name, args = pathlib.Path(sys.argv[0]).name, sys.argv[1:]
with (root / 'events').open('a') as log:
    log.write(json.dumps([name, *args]) + '\n')
if name == 'curl':
    valued = {'-o', '--retry', '--retry-delay', '--retry-max-time', '--connect-timeout'}
    url, output, i = None, None, 0
    while i < len(args):
        if args[i] == '-o':
            output, i = pathlib.Path(args[i + 1]), i + 2
        elif args[i] in valued:
            i += 2
        elif args[i].startswith('-'):
            i += 1
        else:
            url, i = args[i], i + 1
    source = 'manifest' if url.endswith('/manifest.json') else 'binary'
    if 'awscli.amazonaws.com/' in url:
        source = 'sig' if url.endswith('.sig') else 'zip'
    shutil.copyfile(root / source, output)
    if os.environ.get('CORRUPT') == source:
        with output.open('ab') as out: out.write(b'corrupt')
elif name == 'unzip':
    dest = pathlib.Path(args[-1]) / 'aws'
    dest.mkdir(parents=True)
    installer = dest / 'install'
    installer.write_text('#!/bin/sh\nprintf installed > "$RECIPE_FIXTURE/installed"\n')
    installer.chmod(0o755)
    (dest / 'THIRD_PARTY_LICENSES').write_text('fixture attribution')
elif name == 'npm' and args[0] == 'pack':
    dest = pathlib.Path(args[args.index('--pack-destination') + 1])
    for spec in [arg for arg in args if arg.startswith('@')]:
        tgz = spec[1:].replace('/', '-').replace('@', '-') + '.tgz'
        shutil.copyfile(root / 'packs' / tgz, dest / tgz)
        if os.environ.get('CORRUPT') == tgz:
            with (dest / tgz).open('ab') as out: out.write(b'corrupt')
elif name == 'npm' and args[:2] == ['root', '-g']:
    print(root / 'node_modules')
elif name == 'npm' and args[0] == 'install' and args[-1].endswith('.tgz'):
    package = '@openai/codex' if 'openai-codex' in args[-1] else '@anthropic-ai/claude-code'
    dest = root / 'node_modules' / package
    dest.mkdir(parents=True)
    subprocess.run(['tar', '-xzf', args[-1], '-C', dest, '--strip-components=1'], check=True)
elif name == 'gpg':
    sys.exit(subprocess.run([os.environ['REAL_GPG'], *args]).returncode)
'''


def recipe(name):
    text = (ROOT / f"deploy/images/{name}/Dockerfile").read_text()
    runs = [body for _, kind, body in instructions(text) if kind == "RUN"]
    i = next(i for i, body in enumerate(runs) if "curl -fsSL" in body)
    # claude-code's npm path is the next RUN: check-image-pins keeps the retry loop out of a curl RUN.
    return runs[i] + "\n" + runs[i + 1] if name == "claude-code" else runs[i]


def aws_cli_block(name):
    text = (ROOT / f"deploy/images/{name}/Dockerfile").read_text()
    start = text.index("# AWS's published PGP public key")
    return text[start:text.index('ENV AWS_PAGER=""', start)]


class AWSCLICopies(unittest.TestCase):
    # The agent images install the AWS CLI the aws-sso image's way; a pin or a
    # version bumped in one copy and not the others fails here.
    def test_agent_images_carry_the_aws_sso_install(self):
        want = aws_cli_block("aws-sso")
        for name in ["base", "claude-code", "codex-cli"]:
            with self.subTest(image=name):
                self.assertEqual(aws_cli_block(name), want)


def azure_cli_block(name):
    text = (ROOT / f"deploy/images/{name}/Dockerfile").read_text()
    start = text.index("# ── Azure CLI (az)")
    return text[start:text.index("command -v az\n", start)]


class AzureCLICopies(unittest.TestCase):
    # full and harnesses install az one way: a version or key pin moved in one
    # copy and not the other fails here, and so does az in any other image.
    def test_the_two_images_carry_one_install(self):
        want = azure_cli_block("full")
        self.assertEqual(azure_cli_block("harnesses"), want)
        self.assertRegex(want, r"\nARG AZURE_CLI_VERSION=\d+\.\d+\.\d+\n")
        self.assertIn("signed-by=/etc/apt/keyrings/microsoft.gpg", want)
        self.assertIn("https://packages.microsoft.com/repos/azure-cli/ bookworm main", want)
        self.assertIn('"azure-cli=${AZURE_CLI_VERSION}-1~bookworm"', want)
        self.assertIn('[ "$fpr" = "BC528686B50D79E339D3721CEB3E94ADBE1229CF" ]', want)
        # Microsoft's repository serves azure-cli only: every other package name from it is pinned out.
        self.assertIn("/etc/apt/preferences.d/azure-cli", want)
        self.assertIn("Package: *\\nPin: origin packages.microsoft.com\\nPin-Priority: -1", want)
        self.assertIn("Package: azure-cli\\nPin: origin packages.microsoft.com\\nPin-Priority: 500", want)

    def test_no_other_image_carries_az(self):
        for dockerfile in sorted((ROOT / "deploy/images").glob("*/Dockerfile")):
            if dockerfile.parent.name not in ("full", "harnesses"):
                with self.subTest(image=dockerfile.parent.name):
                    self.assertNotIn("azure-cli", dockerfile.read_text())


def sha(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


class ImageRecipes(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.signing = tempfile.TemporaryDirectory(prefix="wardyn-image-signing-")
        cls.sign = Path(cls.signing.name)
        cls.gpg = shutil.which("gpg")
        if not cls.gpg:
            raise RuntimeError("gpg is required to test the recipe's signature path")
        subprocess.run([cls.gpg, "--homedir", str(cls.sign), "--batch", "--pinentry-mode", "loopback",
                        "--passphrase", "", "--quick-generate-key", "Wardyn fixture <fixture@example.invalid>",
                        "rsa1024", "sign", "0"], check=True, capture_output=True)
        (cls.sign / "zip").write_bytes(b"fixture AWS installer")
        subprocess.run([cls.gpg, "--homedir", str(cls.sign), "--batch", "--detach-sign", "--output",
                        str(cls.sign / "sig"), str(cls.sign / "zip")], check=True, capture_output=True)
        cls.key = subprocess.check_output([cls.gpg, "--homedir", str(cls.sign), "--armor", "--export"], stderr=subprocess.DEVNULL)

    @classmethod
    def tearDownClass(cls):
        cls.signing.cleanup()

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="wardyn-image-recipe-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        for directory in ["bin", "claude-stage", "codex-stage", "awscli-stage", "gpg", "lists"]:
            (self.root / directory).mkdir(mode=0o700)
        for command in ["curl", "unzip", "gpg", "npm", "apt-get"]:
            script = self.root / "bin" / command
            script.write_text(STUB)
            script.chmod(0o755)
        (self.root / "events").touch()
        (self.root / "binary").write_bytes(b"fixture native claude")
        (self.root / "manifest").write_text(json.dumps({"platforms": {
            plat: {"checksum": sha(self.root / "binary")} for plat in ["linux-x64", "linux-arm64"]
        }}, indent=2))
        for name in ["zip", "sig"]:
            shutil.copyfile(self.sign / name, self.root / name)
        (self.root / "aws-cli-pubkey.asc").write_bytes(self.key)
        self.env = {**os.environ, "PATH": f"{self.root / 'bin'}:{os.environ['PATH']}",
                    "RECIPE_FIXTURE": str(self.root), "REAL_GPG": self.gpg, "GNUPGHOME": str(self.root / "gpg"),
                    "TARGETARCH": "amd64", "CLAUDE_INSTALL": "native", "CLAUDE_CODE_VERSION": "9.9.9",
                    "CLAUDE_MANIFEST_SHA256": sha(self.root / "manifest"), "AWS_CLI_INSTALL": "download",
                    "AWS_CLI_VERSION": "9.9.9", "AWS_CLI_SHA256": sha(self.root / "zip"),
                    "AWS_CLI_SIG_SHA256": sha(self.root / "sig"), "NPM_REGISTRY": "", "HTTP_PROXY": "", "HTTPS_PROXY": ""}

    def run_recipe(self, name, **overrides):
        script = recipe(name)
        replacements = {
            "/tmp/claude-manifest.json": "/claude-manifest.json", "/usr/local/bin/claude": "/claude",
            "/tmp/awscliv2.zip": "/awscliv2.zip", "/tmp/awscliv2.sig": "/awscliv2.sig",
            "/tmp/awscli-install": "/awscli-install", "/usr/share/doc/aws-cli": "/aws-cli-doc",
            "/var/lib/apt/lists": "/lists", "/claude-stage": "/claude-stage", "/awscli-stage": "/awscli-stage",
            "/aws-cli-pubkey.asc": "/aws-cli-pubkey.asc",
        }
        for old, new in replacements.items():
            script = script.replace(old, str(self.root) + new)
        result = subprocess.run(["/bin/sh", "-c", script], env={**self.env, **overrides}, capture_output=True, text=True)
        self.events = [json.loads(line) for line in (self.root / "events").read_text().splitlines()]
        return result

    def test_claude_native_override(self):
        result = self.run_recipe("claude-code")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual([event[0] for event in self.events], ["curl", "curl"])
        self.assertEqual((self.root / "claude").stat().st_mode & 0o777, 0o755)

    def test_claude_manifest_mismatch(self):
        result = self.run_recipe("claude-code", CORRUPT="manifest")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(len(self.events), 1)
        self.assertFalse((self.root / "claude").exists())

    def test_claude_binary_mismatch(self):
        result = self.run_recipe("claude-code", CORRUPT="binary")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual((self.root / "claude").stat().st_mode & 0o111, 0)

    def test_claude_missing_override(self):
        result = self.run_recipe("claude-code", CLAUDE_MANIFEST_SHA256="")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("requires CLAUDE_MANIFEST_SHA256", result.stderr)
        self.assertEqual(self.events, [])

    def test_claude_channel_refusal(self):
        for channel in ["stable", "latest"]:
            with self.subTest(channel=channel):
                result = self.run_recipe("claude-code", CLAUDE_CODE_VERSION=channel)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("requires an exact", result.stderr)
                self.assertEqual(self.events, [])

    @staticmethod
    def elf(machine):
        # 18 header bytes, then e_machine: all the recipe's guard reads.
        return b"\x7fELF" + bytes(14) + bytes([machine, 0]) + b" staged native"

    def test_claude_staged_channel(self):
        (self.root / "claude-stage/claude-bin").write_bytes(self.elf(0x3e))
        result = self.run_recipe("claude-code", CLAUDE_CODE_VERSION="stable", CLAUDE_MANIFEST_SHA256="")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.root / "claude").read_bytes(), self.elf(0x3e))
        self.assertEqual(self.events, [])

    def test_claude_staged_arch_matches_target(self):
        for target, machine in [("amd64", 0xb7), ("arm64", 0x3e)]:
            with self.subTest(target=target):
                (self.root / "claude-stage/claude-bin").write_bytes(self.elf(machine))
                result = self.run_recipe("claude-code", TARGETARCH=target)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(f"builds for {target}", result.stderr)
                self.assertIn(f"--arch {target}", result.stderr)
                self.assertFalse((self.root / "claude").exists())
        (self.root / "claude-stage/claude-bin").write_bytes(self.elf(0xb7))
        result = self.run_recipe("claude-code", TARGETARCH="arm64")
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_claude_staged_not_elf_installs(self):
        # Only a recognised ELF machine type for the other arch is refused; 0.9.3 installed anything else.
        (self.root / "claude-stage/claude-bin").write_bytes(b"staged native")
        result = self.run_recipe("claude-code")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.root / "claude").read_bytes(), b"staged native")

    @staticmethod
    def not_elf_with_machine_byte(machine):
        # Byte 18 reads as a machine type, but the file is not ELF: it is never refused.
        return b"#!/bin/sh\n" + bytes(8) + bytes([machine, 0]) + b"\nexec launcher\n"

    def test_claude_staged_machine_byte_without_elf_magic_installs(self):
        staged = self.not_elf_with_machine_byte(0x3e)
        (self.root / "claude-stage/claude-bin").write_bytes(staged)
        result = self.run_recipe("claude-code", TARGETARCH="arm64")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.root / "claude").read_bytes(), staged)

    def run_codex(self, name, **overrides):
        text = (ROOT / f"deploy/images/{name}/Dockerfile").read_text()
        script = next(body for _, kind, body in instructions(text) if kind == "RUN" and "/codex-stage/codex-bin" in body)
        script = script.replace("/tmp", str(self.root / "tmp"))
        for old, new in {"/codex-stage": "/codex-stage", "/usr/local/bin/codex": "/codex"}.items():
            script = script.replace(old, str(self.root) + new)
        env = {**self.env, "CODEX_INSTALL": "native", "CODEX_VERSION": "9.9.9", **overrides}
        return subprocess.run(["/bin/sh", "-c", script], env=env, capture_output=True, text=True)

    def pack(self, name, files):
        """A registry tarball the npm stub serves; returns its sha256."""
        (self.root / "tmp").mkdir(exist_ok=True)
        (self.root / "packs").mkdir(exist_ok=True)
        for path, content in files.items():
            (self.root / "src/package" / path).parent.mkdir(parents=True, exist_ok=True)
            (self.root / "src/package" / path).write_text(content)
        subprocess.run(["tar", "-czf", self.root / "packs" / name, "-C", self.root / "src", "package"], check=True)
        shutil.rmtree(self.root / "src")
        return sha(self.root / "packs" / name)

    def test_codex_npm_packages_are_checked(self):
        # The launcher and the per-architecture package are both checked before either is installed.
        main, plat = "openai-codex-9.9.9.tgz", "openai-codex-9.9.9-linux-arm64.tgz"
        env = {"CODEX_INSTALL": "npm", "TARGETARCH": "arm64", "CODEX_SHA256_AMD64": "0" * 64,
               "CODEX_SHA256": self.pack(main, {"bin/codex.js": "launcher"}), "CODEX_SHA256_ARM64": self.pack(plat, {"vendor/codex": "binary"})}
        installed = self.root / "node_modules/@openai/codex"
        for name in ["codex-cli", "harnesses"]:
            for refused in [{"CORRUPT": main}, {"CORRUPT": plat}, {"TARGETARCH": "amd64"}, {"TARGETARCH": "riscv64"}, {"CODEX_SHA256": ""}, {"CODEX_SHA256_ARM64": ""}]:
                with self.subTest(image=name, refused=refused):
                    self.assertNotEqual(self.run_codex(name, **{**env, **refused}).returncode, 0)
                    self.assertFalse(installed.exists())
            with self.subTest(image=name):
                result = self.run_codex(name, **env)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual((installed / "bin/codex.js").read_text(), "launcher")
                self.assertEqual((installed / "node_modules/@openai/codex-linux-arm64/vendor/codex").read_text(), "binary")
                self.assertEqual(list((self.root / "tmp").iterdir()), [])
                shutil.rmtree(installed)

    def test_claude_npm_packages_are_checked(self):
        text = (ROOT / "deploy/images/claude-code/Dockerfile").read_text()
        pin = re.search(r"^ARG CLAUDE_CODE_VERSION=(\S+)$", text, re.M)[1]
        main, plat = f"anthropic-ai-claude-code-{pin}.tgz", f"anthropic-ai-claude-code-linux-x64-{pin}.tgz"
        fixture = {re.search(r"; +sum=([0-9a-f]{64});", recipe("claude-code"))[1]: self.pack(main, {"bin/claude.exe": "stub"}),
                   re.search(rf"{re.escape(pin)}/linux-x64\) plat_sum=([0-9a-f]{{64}});;", text)[1]: self.pack(plat, {"claude": "binary"})}
        script = recipe("claude-code").replace("/tmp", str(self.root / "tmp"))
        for real, ours in fixture.items():
            script = script.replace(real, ours)
        env = {"CLAUDE_INSTALL": "npm", "CLAUDE_CODE_VERSION": pin, "CLAUDE_MANIFEST_SHA256": ""}
        installed = self.root / "node_modules/@anthropic-ai/claude-code"
        with unittest.mock.patch(f"{__name__}.recipe", lambda _: script):
            for corrupt in [main, plat]:
                with self.subTest(corrupt=corrupt):
                    self.assertNotEqual(self.run_recipe("claude-code", CORRUPT=corrupt, **env).returncode, 0)
                    self.assertFalse(installed.exists())
            result = self.run_recipe("claude-code", **env)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((installed / "bin/claude.exe").read_text(), "binary")
        self.assertEqual((installed / "node_modules/@anthropic-ai/claude-code-linux-x64/claude").read_text(), "binary")

    def test_codex_staged_arch_matches_target(self):
        # Both images that install the staged codex-bin refuse only a recognised ELF for the other arch.
        for name in ["codex-cli", "harnesses"]:
            for target, machine in [("amd64", 0xb7), ("arm64", 0x3e)]:
                with self.subTest(image=name, target=target):
                    (self.root / "codex").unlink(missing_ok=True)
                    (self.root / "codex-stage/codex-bin").write_bytes(self.elf(machine))
                    result = self.run_codex(name, TARGETARCH=target)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn(f"builds for {target}", result.stderr)
                    self.assertIn(f"codex-cli --arch {target}", result.stderr)
                    self.assertFalse((self.root / "codex").exists())
            for staged in [self.elf(0xb7), b"#!/bin/sh\nexec launcher\n", self.not_elf_with_machine_byte(0x3e)]:
                with self.subTest(image=name, staged=staged[:4]):
                    (self.root / "codex").unlink(missing_ok=True)
                    (self.root / "codex-stage/codex-bin").write_bytes(staged)
                    result = self.run_codex(name, TARGETARCH="arm64")
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual((self.root / "codex").read_bytes(), staged)

    def test_claude_npm_channel(self):
        result = self.run_recipe("claude-code", CLAUDE_INSTALL="npm", CLAUDE_CODE_VERSION="stable", CLAUDE_MANIFEST_SHA256="")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.events, [["npm", "install", "-g", "@anthropic-ai/claude-code@stable"], ["npm", "config", "delete", "proxy", "https-proxy"]])

    def test_claude_npm_build_proxy_not_kept(self):
        # The build proxy reaches the install, then leaves the image user's npm config in the same RUN.
        result = self.run_recipe("claude-code", CLAUDE_INSTALL="npm", CLAUDE_CODE_VERSION="stable", CLAUDE_MANIFEST_SHA256="", HTTPS_PROXY="http://proxy.invalid:3128")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.events, [
            ["npm", "config", "set", "https-proxy", "http://proxy.invalid:3128"],
            ["npm", "install", "-g", "@anthropic-ai/claude-code@stable"],
            ["npm", "config", "delete", "proxy", "https-proxy"],
        ])

    def test_claude_npm_build_with_no_proxy_set(self):
        # Docker passes no proxy build arg when the build names none, and the recipe runs under set -u.
        for k in ("HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"):
            self.env.pop(k, None)
        result = self.run_recipe("claude-code", CLAUDE_INSTALL="npm", CLAUDE_CODE_VERSION="stable", CLAUDE_MANIFEST_SHA256="")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.events, [["npm", "install", "-g", "@anthropic-ai/claude-code@stable"], ["npm", "config", "delete", "proxy", "https-proxy"]])

    def test_aws_override_keeps_gpg(self):
        result = self.run_recipe("aws-sso")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual([event[0] for event in self.events], ["curl", "curl", "gpg", "gpg", "unzip", "apt-get"])
        self.assertTrue((self.root / "installed").exists())

    def test_aws_hash_refusals(self):
        for source in ["zip", "sig"]:
            with self.subTest(source=source):
                (self.root / "events").write_text("")
                result = self.run_recipe("aws-sso", CORRUPT=source)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual([event[0] for event in self.events], ["curl", "curl"])
                self.assertFalse((self.root / "installed").exists())

    def test_aws_signature_refusal_after_valid_hashes(self):
        (self.root / "zip").write_bytes(b"tampered installer with a matching SHA override")
        result = self.run_recipe("aws-sso", AWS_CLI_SHA256=sha(self.root / "zip"))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("BAD signature", result.stderr)
        self.assertEqual([event[0] for event in self.events], ["curl", "curl", "gpg", "gpg"])
        self.assertFalse((self.root / "installed").exists())

    def test_aws_missing_override(self):
        for missing in ["AWS_CLI_SHA256", "AWS_CLI_SIG_SHA256"]:
            with self.subTest(missing=missing):
                result = self.run_recipe("aws-sso", **{missing: ""})
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("requires AWS_CLI_SHA256 and AWS_CLI_SIG_SHA256", result.stderr)
                self.assertEqual(self.events, [])

    def test_aws_staged(self):
        (self.root / "awscli-stage/awscliv2-bin").write_bytes(b"trusted staged installer")
        result = self.run_recipe("aws-sso", AWS_CLI_INSTALL="staged", AWS_CLI_SHA256="", AWS_CLI_SIG_SHA256="")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual([event[0] for event in self.events], ["unzip", "apt-get"])
        self.assertIn("trust the staging host", result.stdout)

    def test_aws_missing_stage(self):
        result = self.run_recipe("aws-sso", AWS_CLI_INSTALL="staged")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("is not staged", result.stderr)
        self.assertEqual(self.events, [])

    def test_hash_override_shape(self):
        invalid = ["abc", "a" * 63, "a" * 65, "g" * 64, "a" * 32 + "\n" + "a" * 32,
                   "a" * 64 + "\n", " " + "a" * 64, "a" * 64 + " "]
        overrides = [("claude-code", "CLAUDE_MANIFEST_SHA256"),
                     ("aws-sso", "AWS_CLI_SHA256"), ("aws-sso", "AWS_CLI_SIG_SHA256")]
        for name, variable in overrides:
            for value in invalid:
                with self.subTest(recipe=name, variable=variable, value=repr(value)):
                    (self.root / "events").write_text("")
                    result = self.run_recipe(name, **{variable: value})
                    self.assertNotEqual(result.returncode, 0)
                    self.assertEqual(self.events, [])

    def test_uppercase_hash_overrides(self):
        for name, variables in [("claude-code", ["CLAUDE_MANIFEST_SHA256"]),
                                ("aws-sso", ["AWS_CLI_SHA256", "AWS_CLI_SIG_SHA256"])]:
            with self.subTest(recipe=name):
                result = self.run_recipe(name, **{key: self.env[key].upper() for key in variables})
                self.assertEqual(result.returncode, 0, result.stderr)


class TestHarnessesRecipe(unittest.TestCase):
    """The multi-CLI harnesses image: same Codex version and hashes as codex-cli, local build only."""

    @staticmethod
    def codex_pin(name):
        pins = re.findall(r"^ARG (CODEX_(?:VERSION|SHA256\w*)=\S+)$", (ROOT / f"deploy/images/{name}/Dockerfile").read_text(), re.M)
        return pins

    def test_codex_pin_matches_codex_cli(self):
        harnesses, codex_cli = self.codex_pin("harnesses"), self.codex_pin("codex-cli")
        self.assertEqual(len(codex_cli), 4)
        self.assertEqual(harnesses, codex_cli)

    def test_in_no_release_or_nightly_matrix(self):
        for workflow in sorted((ROOT / ".github/workflows").glob("*.yml")):
            with self.subTest(workflow=workflow.name):
                self.assertNotRegex(workflow.read_text(), r"images/harnesses|agent-harnesses|- name: harnesses\b")

    def test_recipe_is_wired(self):
        dockerfile = (ROOT / "deploy/images/harnesses/Dockerfile").read_text()
        self.assertIn("LicenseRef-Anthropic-Terms", dockerfile)
        self.assertIn("deploy/images/common/agent-run-set /usr/local/bin/agent-run", dockerfile)
        for harness in ["claude-code", "codex-cli"]:
            self.assertIn(f"deploy/images/{harness}/agent-run /usr/local/lib/wardyn/harness/{harness}/agent-run", dockerfile)


class ConsoleBuild(unittest.TestCase):
    def test_no_dependency_may_run_an_install_script(self):
        package = json.loads((ROOT / "ui/package.json").read_text())
        self.assertEqual(package["pnpm"]["onlyBuiltDependencies"], [])


class AsciinemaWithoutPkgResources(unittest.TestCase):
    """agent-base and agent-codex-cli install asciinema from a deb repacked inline, so python3-pkg-resources and its jaraco chain stay out."""

    def test_both_images_repack_inline_with_every_refusal(self):
        for name in ["base", "codex-cli"]:
            with self.subTest(image=name):
                text = (ROOT / f"deploy/images/{name}/Dockerfile").read_text()
                self.assertNotIn("asciinema-deb.sh", text)
                self.assertIn("apt-get download asciinema", text)
                self.assertIn("/tmp/asciinema-wardyn.deb", text)
                self.assertNotRegex(text, r"(?m)^\s+asciinema \\$")
                self.assertIn("grep -rIl 'pkg_resources' asciinema-src/usr", text)
                self.assertIn("grep -qx 'Depends: python3:any, python3-pkg-resources' asciinema-src/DEBIAN/control", text)
                self.assertIn("Version: \\1+wardyn1", text)
                # Live RUN continuation lines, not comments: a guard moved into a `#` line passes assertIn.
                self.assertRegex(text, r"(?m)^\s+&& if dpkg -s python3-pkg-resources >/dev/null 2>&1; then exit 1; fi \\$")
                self.assertRegex(text, r"(?m)^\s+&& if dpkg -s python3-jaraco\.context >/dev/null 2>&1; then exit 1; fi$")

    def test_the_recipe_has_no_script_image_scope_cannot_model(self):
        self.assertFalse((ROOT / "deploy/images/common/asciinema-deb.sh").exists())


class FullImageHomeOwnership(unittest.TestCase):
    """`install -d -o agent` owns only the directories it names: a parent it creates on the way stays root:root 0755."""

    def test_install_d_names_every_parent_under_home(self):
        text = (ROOT / "deploy/images/full/Dockerfile").read_text().replace("\\\n", " ")
        checked = 0
        for line in text.splitlines():
            m = re.match(r"RUN install -d -o agent -g agent ([^&]+?)(?:&&|$)", line.strip())
            if not m:
                continue
            named = set(m.group(1).split())
            for path in sorted(named):
                parent = str(Path(path).parent)
                while parent.startswith("/home/agent/"):
                    checked += 1
                    self.assertIn(parent, named, f"{path}: install -d would leave {parent} root-owned; name it")
                    parent = str(Path(parent).parent)
        self.assertGreater(checked, 0)


if __name__ == "__main__":
    unittest.main(verbosity=2)
