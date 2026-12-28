import hashlib
import io
import json
import os
from pathlib import Path
import platform
import shutil
import subprocess
import tarfile
import tempfile
import unittest


VERSION = "v0.1.5+master.abc123"
INSTALLER = Path(__file__).with_name("install-release.sh")


class InstallReleaseTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="telos release's ")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.release = self.root / "releases" / VERSION
        self.release.mkdir(parents=True)
        self.binaries = self.root / "bin"
        self.skills = self.root / "custom skills"
        system = platform.system().lower()
        arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(
            platform.machine(), platform.machine()
        )
        self.cli_artifact = f"telos-{system}-{arch}"
        self.daemon_artifact = f"telosd-{system}-{arch}"
        for artifact in (self.cli_artifact, self.daemon_artifact):
            (self.release / artifact).write_bytes(f"released {artifact}".encode())
        self.write_skill()
        self.write_checksums()
        self.installer = self.root / "install.sh"
        self.installer.write_text(
            INSTALLER.read_text()
            .replace("@TELOS_VERSION@", VERSION)
            .replace("@TELOS_SKILL_VERSION@", VERSION[1:])
        )

    def write_skill(self, name="SKILL.md"):
        with tarfile.open(self.release / "telos-cli-skill.tar.gz", "w:gz") as archive:
            data = b"released skill"
            entry = tarfile.TarInfo(name)
            entry.size = len(data)
            entry.mode = 0o644
            archive.addfile(entry, io.BytesIO(data))

    def write_checksums(self):
        files = (
            self.cli_artifact,
            self.daemon_artifact,
            "telos-cli-skill.tar.gz",
        )
        (self.release / "SHA256SUMS").write_text(
            "".join(
                f"{hashlib.sha256((self.release / name).read_bytes()).hexdigest()}  {name}\n"
                for name in files
            )
        )

    def install(self, local=False, remember_skills=False, extra_env=None, args=()):
        env = dict(os.environ)
        # Keep the installer away from the real home, ~/.claude included.
        env["HOME"] = str(self.root / "home")
        env["TELOS_INSTALL_DIR"] = str(self.binaries)
        env["TELOS_RELEASE_BASE_URL"] = (self.root / "releases").as_uri()
        if remember_skills:
            env.pop("TELOS_AGENT_SKILLS_DIR", None)
        else:
            env["TELOS_AGENT_SKILLS_DIR"] = str(self.skills)
        env.update(extra_env or {})
        command = ["sh", str(self.installer), *args]
        if local:
            command.append("--with-telosd")
        return subprocess.run(
            command,
            env=env,
            text=True,
            capture_output=True,
            check=False,
        )

    def assert_installed(self, local=False):
        self.assertEqual(
            (self.binaries / "telos").read_bytes(),
            (self.release / self.cli_artifact).read_bytes(),
        )
        self.assertEqual((self.binaries / "telos").stat().st_mode & 0o777, 0o755)
        self.assertEqual((self.skills / "telos-cli" / "SKILL.md").read_bytes(), b"released skill")
        self.assertEqual(
            (self.binaries / ".telos-skill-path").read_text(),
            str(self.skills / "telos-cli") + "\n",
        )
        if local:
            self.assertEqual(
                (self.binaries / "telosd").read_bytes(),
                (self.release / self.daemon_artifact).read_bytes(),
            )
        else:
            self.assertFalse((self.binaries / "telosd").exists())
        self.assertEqual(list(self.binaries.glob(".telos-install.*")), [])
        self.assertEqual(list(self.skills.glob(".telos-cli.*")), [])

    def test_default_installs_cloud_client_without_fetching_daemon(self):
        (self.release / self.daemon_artifact).unlink()
        result = self.install()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_installed()
        self.assertNotIn("pi", result.stdout)

    def test_local_runtime_is_explicit(self):
        result = self.install(local=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_installed(local=True)

    def test_daemon_only_uses_pinned_artifact_without_cli_or_skill_access(self):
        digest = hashlib.sha256((self.release / self.daemon_artifact).read_bytes()).hexdigest()
        for name in ("SHA256SUMS", self.cli_artifact, "telos-cli-skill.tar.gz"):
            (self.release / name).unlink()
        self.binaries.mkdir()
        (self.binaries / "telos").write_bytes(b"local CLI")
        (self.binaries / ".telos-skill-path").write_text("unrelated")
        result = self.install(
            args=("--telosd-only",), extra_env={"TELOS_TELOSD_DIGEST": "sha256:" + digest}
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.binaries / "telos").read_bytes(), b"local CLI")
        self.assertEqual((self.binaries / ".telos-skill-path").read_text(), "unrelated")
        self.assertFalse(self.skills.exists())
        self.assertEqual((self.binaries / "telosd").read_bytes(), (self.release / self.daemon_artifact).read_bytes())
        self.assertEqual((self.binaries / "telosd").stat().st_mode & 0o777, 0o755)

    def test_daemon_only_rejects_wrong_pin_even_when_release_checksums_match(self):
        self.assertEqual(self.install(args=("--telosd-only",)).returncode, 0)
        self.assertFalse((self.binaries / "telos").exists())
        (self.binaries / "telosd").write_bytes(b"working daemon")
        for pin in ("sha256:" + "0" * 64, "wrong"):
            result = self.install(
                args=("--telosd-only",), extra_env={"TELOS_TELOSD_DIGEST": pin}
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual((self.binaries / "telosd").read_bytes(), b"working daemon")
            self.assert_no_staging_left()

    def test_conflicting_modes_install_nothing(self):
        self.assertNotEqual(self.install(local=True, args=("--telosd-only",)).returncode, 0)
        self.assertFalse(self.binaries.exists())

    def test_help_and_unknown_options_do_not_install(self):
        for option in ("--help", "-h", "--with-telos"):
            with self.subTest(option=option):
                result = self.install(args=(option,))
                if option == "--with-telos":
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("unknown option", result.stderr)
                else:
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertIn("--with-telosd", result.stdout)
                    self.assertIn("TELOS_INSTALL_DIR", result.stdout)
                self.assertFalse(self.binaries.exists())
                self.assertFalse(self.skills.exists())

    def test_piped_installer_accepts_runtime_flag(self):
        env = dict(os.environ)
        # Keep the installer away from the real home, ~/.claude included.
        env["HOME"] = str(self.root / "home")
        env["TELOS_INSTALL_DIR"] = str(self.binaries)
        env["TELOS_AGENT_SKILLS_DIR"] = str(self.skills)
        env["TELOS_RELEASE_BASE_URL"] = (self.root / "releases").as_uri()
        result = subprocess.run(
            ["sh", "-s", "--", "--with-telosd"],
            input=self.installer.read_text(),
            env=env,
            text=True,
            capture_output=True,
            check=False,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_installed(local=True)

    def test_default_locations_are_under_home(self):
        home = self.root / "home"
        result = self.install(
            extra_env={
                "HOME": str(home),
                "TELOS_INSTALL_DIR": "",
                "TELOS_AGENT_SKILLS_DIR": "",
            }
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.binaries = home / ".local/bin"
        self.skills = home / ".agents/skills"
        self.assert_installed()

    def test_missing_path_entry_prints_the_line_to_add(self):
        home = self.root / "home"
        for shell, profile in (("/bin/zsh", "~/.zshrc"), ("/bin/sh", "~/.profile")):
            with self.subTest(shell=shell):
                result = self.install(
                    extra_env={
                        "HOME": str(home),
                        "SHELL": shell,
                        "PATH": "/usr/bin:/bin",
                        "TELOS_INSTALL_DIR": "",
                    }
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                line = 'export PATH="$HOME/.local/bin:$PATH"'
                self.assertIn(f"  echo '{line}' >> {profile}\n", result.stdout)
                self.assertIn(f"Then open a new terminal, or run: {line}\n", result.stdout)

    def test_links_the_skill_for_claude_code(self):
        home = self.root / "home"
        link = home / ".claude/skills/telos-cli"
        self.assertEqual(self.install().returncode, 0)
        self.assertFalse(link.is_symlink(), "no ~/.claude, so no link")

        (home / ".claude").mkdir(parents=True)
        result = self.install()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((link / "SKILL.md").read_bytes(), b"released skill")

    def test_leaves_a_claude_code_copy_alone(self):
        own = self.root / "home/.claude/skills/telos-cli"
        own.mkdir(parents=True)
        (own / "SKILL.md").write_text("my own copy")
        result = self.install()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((own / "SKILL.md").read_text(), "my own copy")

    def test_reinstall_preserves_existing_local_runtime_and_custom_skill_path(self):
        self.assertEqual(self.install(local=True).returncode, 0)
        (self.binaries / "telosd").write_bytes(b"older runtime")
        (self.skills / "telos-cli" / "obsolete.md").write_text("old reference")
        result = self.install(remember_skills=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_installed(local=True)
        self.assertFalse((self.skills / "telos-cli" / "obsolete.md").exists())

    def test_bad_skill_checksum_keeps_existing_installation(self):
        self.assertEqual(self.install(local=True).returncode, 0)
        (self.binaries / "telos").write_bytes(b"old CLI")
        (self.binaries / "telosd").write_bytes(b"old runtime")
        (self.release / "telos-cli-skill.tar.gz").write_bytes(b"corrupted skill")
        result = self.install()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("checksum verification failed", result.stderr)
        self.assertEqual((self.binaries / "telos").read_bytes(), b"old CLI")
        self.assertEqual((self.binaries / "telosd").read_bytes(), b"old runtime")
        self.assertEqual((self.skills / "telos-cli" / "SKILL.md").read_bytes(), b"released skill")

    def test_incomplete_skill_is_rejected_before_binaries_change(self):
        self.binaries.mkdir()
        (self.binaries / "telos").write_bytes(b"old CLI")
        (self.binaries / "telosd").write_bytes(b"old runtime")
        self.write_skill(name="missing.md")
        self.write_checksums()
        result = self.install()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("missing SKILL.md", result.stderr)
        self.assertEqual((self.binaries / "telos").read_bytes(), b"old CLI")
        self.assertEqual((self.binaries / "telosd").read_bytes(), b"old runtime")
        self.assertFalse((self.skills / "telos-cli").exists())
        self.assertEqual(list(self.binaries.glob(".telos-install.*")), [])
        self.assertEqual(list(self.skills.glob(".telos-cli.*")), [])

    def install_with_failing_move(self, failure, local=False):
        """Install with an `mv` that fails, or terminates the installer, at one step."""
        tools = self.root / "tools"
        tools.mkdir(exist_ok=True)
        move = tools / "mv"
        move.write_text(
            "#!/bin/sh\n"
            'if [ "$1" = -f ]; then shift; fi\n'
            'case "$INSTALL_TEST_FAILURE" in\n'
            '  skill-aside) [ "$1" = "$INSTALL_TEST_SKILL_TARGET" ] && exit 73 ;;\n'
            '  daemon-replacement) [ "$2" = "$INSTALL_TEST_DAEMON_TARGET" ] && exit 73 ;;\n'
            '  cli-replacement) [ "$2" = "$INSTALL_TEST_CLI_TARGET" ] && exit 73 ;;\n'
            '  terminate) [ "$2" = "$INSTALL_TEST_CLI_TARGET" ] && kill -TERM "$PPID" && exit 73 ;;\n'
            "esac\n"
            'exec /bin/mv "$@"\n'
        )
        move.chmod(0o755)
        return self.install(
            local=local,
            extra_env={
                "PATH": str(tools) + os.pathsep + os.environ["PATH"],
                "INSTALL_TEST_FAILURE": failure,
                "INSTALL_TEST_SKILL_TARGET": str(self.skills / "telos-cli"),
                "INSTALL_TEST_CLI_TARGET": str(self.binaries / "telos"),
                "INSTALL_TEST_DAEMON_TARGET": str(self.binaries / "telosd"),
            },
        )

    def assert_no_staging_left(self):
        self.assertEqual(list(self.binaries.glob(".telos-install.*")), [])
        self.assertEqual(list(self.skills.glob(".telos-cli.*")), [])

    def test_replacement_failures_keep_a_working_cli(self):
        self.assertEqual(self.install(local=True).returncode, 0)
        # Each failure lists what is new afterwards; the CLI is always the old one.
        for failure, updated in (
            ("skill-aside", ()),
            ("daemon-replacement", ("skill",)),
            ("cli-replacement", ("skill", "daemon")),
        ):
            with self.subTest(failure=failure):
                (self.binaries / "telos").write_bytes(b"old CLI")
                (self.binaries / "telosd").write_bytes(b"old runtime")
                (self.skills / "telos-cli" / "SKILL.md").write_bytes(b"old skill")
                result = self.install_with_failing_move(failure)
                self.assertNotEqual(result.returncode, 0)
                if updated:
                    self.assertIn("run the installer again to finish", result.stderr)
                self.assertEqual((self.binaries / "telos").read_bytes(), b"old CLI")
                self.assertEqual(
                    (self.binaries / "telosd").read_bytes(),
                    (self.release / self.daemon_artifact).read_bytes()
                    if "daemon" in updated
                    else b"old runtime",
                )
                self.assertEqual(
                    (self.skills / "telos-cli" / "SKILL.md").read_bytes(),
                    b"released skill" if "skill" in updated else b"old skill",
                )
                self.assert_no_staging_left()
                result = self.install()
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assert_installed(local=True)

        shutil.rmtree(self.binaries)
        shutil.rmtree(self.skills)
        result = self.install_with_failing_move("daemon-replacement", local=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse((self.binaries / "telos").exists())
        self.assertFalse((self.binaries / "telosd").exists())
        self.assert_no_staging_left()
        result = self.install(local=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_installed(local=True)

    def test_termination_cleans_up_once_and_keeps_the_cli(self):
        self.assertEqual(self.install(local=True).returncode, 0)
        (self.binaries / "telos").write_bytes(b"old CLI")
        result = self.install_with_failing_move("terminate")
        self.assertEqual(result.returncode, 143, result.stderr)
        self.assertEqual((self.binaries / "telos").read_bytes(), b"old CLI")
        self.assertEqual((self.skills / "telos-cli" / "SKILL.md").read_bytes(), b"released skill")
        self.assertTrue((self.binaries / "telosd").exists())
        self.assert_no_staging_left()

    def test_symlinked_installation_is_updated_where_it_points(self):
        self.assertEqual(self.install(local=True).returncode, 0)
        real = self.root / "real bin"
        real.mkdir()
        for name, link in (("telos", real / "telos"), ("telosd", Path("..") / "real bin" / "telosd")):
            (real / name).write_bytes(b"old " + name.encode())
            (self.binaries / name).unlink()
            (self.binaries / name).symlink_to(link)
        real_skill = self.root / "real skill"
        shutil.move(str(self.skills / "telos-cli"), str(real_skill))
        (real_skill / "SKILL.md").write_bytes(b"old skill")
        (self.skills / "telos-cli").symlink_to(real_skill)
        result = self.install()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_installed(local=True)
        for path in (self.binaries / "telos", self.binaries / "telosd", self.skills / "telos-cli"):
            self.assertTrue(path.is_symlink(), path)
        self.assertEqual((real / "telos").read_bytes(), (self.release / self.cli_artifact).read_bytes())
        self.assertEqual((real / "telosd").read_bytes(), (self.release / self.daemon_artifact).read_bytes())
        self.assertEqual((real_skill / "SKILL.md").read_bytes(), b"released skill")
        self.assertEqual(list(real.glob(".telos-install.*")), [])
        self.assertEqual(list(self.root.glob(".telos-cli.*")), [])

    def test_release_builder_keeps_both_binaries_for_hosted_bootstrap(self):
        repository = self.root / "repo"
        scripts = repository / "scripts"
        scripts.mkdir(parents=True)
        for name in ("build-release.sh", "install-release.sh"):
            shutil.copyfile(INSTALLER.with_name(name), scripts / name)
        outputs = self.root / "build outputs"
        outputs.mkdir()
        artifacts = [
            f"{binary}-{system}-{arch}"
            for binary in ("telos", "telosd")
            for system in ("darwin", "linux")
            for arch in ("amd64", "arm64")
        ]
        for artifact in artifacts:
            (outputs / artifact).write_bytes(artifact.encode())
        shutil.copyfile(self.release / "telos-cli-skill.tar.gz", outputs / "telos-cli-skill.tar.gz")
        tools = self.root / "build tools"
        tools.mkdir()
        bazel = tools / "bazel"
        bazel.write_text(
            "#!/bin/sh\n"
            'if [ "$1" = build ]; then exit 0; fi\n'
            'for arg in "$@"; do label="$arg"; done\n'
            'case "$label" in\n'
            '  //skills:telos_cli_bundle) artifact=telos-cli-skill.tar.gz ;;\n'
            '  *) artifact="$(printf %s "${label##*:}" | tr _ -)" ;;\n'
            'esac\n'
            'printf "%s/%s\\n" "$INSTALL_TEST_BUILD_OUTPUTS" "$artifact"\n'
        )
        bazel.chmod(0o755)
        env = dict(os.environ)
        env["PATH"] = str(tools) + os.pathsep + env["PATH"]
        env["INSTALL_TEST_BUILD_OUTPUTS"] = str(outputs)
        env.pop("TELOS_DARWIN_CODESIGN_IDENTITY", None)
        result = subprocess.run(
            ["bash", str(scripts / "build-release.sh"), VERSION],
            env=env,
            text=True,
            capture_output=True,
            check=False,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        release = repository / "dist" / VERSION
        manifest = json.loads((release / "manifest.json").read_text())
        self.assertEqual(manifest["version"], VERSION)
        self.assertEqual(len(manifest["platforms"]), 4)
        for entry in manifest["platforms"]:
            suffix = f"{entry['os']}-{entry['arch']}"
            self.assertEqual(entry["telos"], f"telos-{suffix}")
            self.assertEqual(entry["telosd"], f"telosd-{suffix}")
        checksums = (release / "SHA256SUMS").read_text()
        for artifact in artifacts + ["telos-cli-skill.tar.gz", "install.sh"]:
            digest = hashlib.sha256((release / artifact).read_bytes()).hexdigest()
            self.assertIn(f"{digest}  {artifact}\n", checksums)
        self.assertNotIn("@TELOS_", (release / "install.sh").read_text())


if __name__ == "__main__":
    unittest.main()
