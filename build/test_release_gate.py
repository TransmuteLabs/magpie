import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import textwrap
import unittest
from unittest.mock import patch

import release_gate as gate

REPO = "TransmuteLabs/magpie"
SHA = "a" * 40


def run(**changes):
    value = {"id": 30, "run_attempt": 1, "head_sha": SHA, "head_branch": "devzeus",
             "event": "push", "path": ".github/workflows/test.yml",
             "head_repository": {"full_name": REPO}, "status": "completed", "conclusion": "success"}
    value.update(changes)
    return value


class ReleaseGateTest(unittest.TestCase):
    def test_accepts_only_exact_source(self):
        for changes in ({"head_sha": "b" * 40}, {"head_branch": "main"},
                        {"event": "pull_request"}, {"path": ".github/workflows/fork-release.yml"},
                        {"head_repository": {"full_name": "foreign/magpie"}}, {"head_repository": None}):
            with self.subTest(changes=changes):
                self.assertIsNone(gate.latest_test({"workflow_runs": [run(**changes)]}, REPO, SHA))
        for event in ("push", "workflow_dispatch"):
            self.assertEqual(gate.latest_test({"workflow_runs": [run(event=event)]}, REPO, SHA)["id"], 30)

    def test_qualified_path_preserves_workflow_and_ref(self):
        for suffix in ("", "@devzeus", "@refs/heads/devzeus", "@" + SHA):
            with self.subTest(suffix=suffix):
                self.assertIsNotNone(gate.latest_test({"workflow_runs": [run(path=".github/workflows/test.yml" + suffix)]}, REPO, SHA))
        for path in (".github/workflows/test.yml@main", ".github/workflows/test.yml@refs/heads/main",
                     ".github/workflows/test.yml@" + "b" * 40, ".github/workflows/test.yml@",
                     ".github/workflows/test.yml@devzeus@main", ".github/workflows/other.yml@devzeus"):
            with self.subTest(path=path):
                self.assertIsNone(gate.latest_test({"workflow_runs": [run(path=path)]}, REPO, SHA))

    def test_qualified_new_failure_still_supersedes_old_green(self):
        payload = {"workflow_runs": [run(id=29), run(path=".github/workflows/test.yml@devzeus", conclusion="failure")]}
        with self.assertRaisesRegex(ValueError, "failure"):
            gate.wait_for_test(REPO, SHA, 1, fetch=lambda *_: payload)

    def test_newest_failure_cannot_reuse_older_green(self):
        payload = {"workflow_runs": [run(id=29), run(conclusion="failure")]}
        with self.assertRaisesRegex(ValueError, "failure"):
            gate.wait_for_test(REPO, SHA, 1, fetch=lambda *_: payload)

    def test_rerun_attempt_is_not_previous_success(self):
        payload = {"workflow_runs": [run(), run(run_attempt=2, conclusion="cancelled")]}
        with self.assertRaisesRegex(ValueError, "cancelled"):
            gate.wait_for_test(REPO, SHA, 1, fetch=lambda *_: payload)

    def test_all_non_success_terminal_conclusions_refuse(self):
        for conclusion in ("failure", "cancelled", "skipped", "neutral", "timed_out", "action_required", None):
            with self.subTest(conclusion=conclusion), self.assertRaises(ValueError):
                gate.wait_for_test(REPO, SHA, 1, fetch=lambda *_: {"workflow_runs": [run(conclusion=conclusion)]})

    def test_missing_pending_and_newer_pending_timeout(self):
        for runs in ([], [run(status="queued")], [run(id=29), run(status="in_progress")]):
            clock = iter([0, 1])
            with self.subTest(runs=runs), self.assertRaises(TimeoutError):
                gate.wait_for_test(REPO, SHA, 1, fetch=lambda *_: {"workflow_runs": runs}, clock=lambda: next(clock))

    def test_queued_then_completed(self):
        payloads = iter([{"workflow_runs": []}, {"workflow_runs": [run(status="in_progress")]}, {"workflow_runs": [run()]}])
        waits = []
        gate.wait_for_test(REPO, SHA, 60, fetch=lambda *_: next(payloads), clock=lambda: 0, sleep=waits.append)
        self.assertEqual(waits, [30, 30])

    def test_unreadable_is_not_success(self):
        for payload in ({}, [], {"workflow_runs": None}, {"workflow_runs": [None]}, {"workflow_runs": [run(id=None)]},
                        {"workflow_runs": [run(id=True)]}, {"workflow_runs": [run(run_attempt=0)]},
                        {"workflow_runs": [run()], "total_count": 101}):
            with self.subTest(payload=payload), self.assertRaises(ValueError):
                gate.latest_test(payload, REPO, SHA)
        with patch.object(gate.subprocess, "run", side_effect=subprocess.CalledProcessError(1, ["gh"])):
            with self.assertRaises(subprocess.CalledProcessError):
                gate.fetch_runs(REPO, SHA)

    def test_api_selects_workflow_and_commit(self):
        with patch.object(gate.subprocess, "run", return_value=subprocess.CompletedProcess([], 0, stdout=json.dumps({"workflow_runs": []}))) as call:
            gate.fetch_runs(REPO, SHA)
        command = call.call_args.args[0]
        self.assertIn("/actions/workflows/test.yml/runs?", command[-1])
        self.assertIn("head_sha=" + SHA, command[-1])
        self.assertEqual(call.call_args.kwargs["timeout"], 60)

    def test_publishing_does_not_block_on_ci_tests(self):
        root = Path(__file__).resolve().parents[1]
        workflow = root.joinpath(".github/workflows/fork-release.yml").read_text()
        release = workflow.split("\n  release:\n", 1)[1]
        self.assertIn("needs: [check, app, linux]", release)
        self.assertIn("if: github.ref == 'refs/heads/devzeus' && needs.check.outputs.release == 'yes'", release)
        for job in ("app", "linux"):
            block = workflow.split(f"\n  {job}:\n", 1)[1].split("\n  windows:" if job == "app" else "\n  release:", 1)[0]
            self.assertIn("if: github.event_name == 'workflow_dispatch' ||", block)
            self.assertIn("format('0.0.0-{0}', github.sha)", block)
        self.assertNotIn("\n  verified:\n", workflow)
        self.assertNotIn("release_gate.py", workflow)
        test_workflow = root.joinpath(".github/workflows/test.yml").read_text()
        push_block = test_workflow.split("\non:\n", 1)[1].split("\njobs:\n", 1)[0]
        self.assertNotIn("devzeus", push_block)
        self.assertIn("workflow_dispatch:", push_block)

    def test_command_refuses_failed_tests_and_accepts_success(self):
        # Exercise the installed command boundary without a GitHub connection
        # or a developer token. The fake gh is the entire API fixture.
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            executable = root / "gh"
            executable.write_text("#!/usr/bin/env python3\nfrom pathlib import Path\nprint(Path(__file__).with_name('reply.json').read_text())\n")
            executable.chmod(0o700)
            env = {"PATH": str(root) + os.pathsep + os.defpath, "HOME": directory}
            command = [sys.executable, str(Path(gate.__file__).resolve()), REPO, SHA, "--timeout", "1"]
            for suffix in ("", "@devzeus", "@refs/heads/devzeus", "@" + SHA):
                for conclusion in ("failure", "success", "cancelled"):
                    with self.subTest(conclusion=conclusion, suffix=suffix):
                        value = run(conclusion=conclusion, path=".github/workflows/test.yml" + suffix)
                        (root / "reply.json").write_text(json.dumps({"total_count": 1, "workflow_runs": [value]}))
                        result = subprocess.run(command, env=env, capture_output=True, text=True, timeout=10)
                        self.assertEqual(result.returncode == 0, conclusion == "success", result.stderr)


class ForkVersionGateTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        workflow = Path(__file__).resolve().parents[1].joinpath(".github/workflows/fork-release.yml").read_text()
        step = workflow.split("\n      - name: New upstream version merged?\n", 1)[1].split("\n  app:", 1)[0]
        self.script = textwrap.dedent(step.split("\n        run: |\n", 1)[1])
        for name, code in {
            "gh": r"""#!/bin/sh
printf '%s\n' "$*" >> "$HOME/gh.calls"
[ "$RELEASE_API_EXIT" = 0 ] || exit "$RELEASE_API_EXIT"
printf '%s\n' "$RELEASE_TAGS"
""",
            "git": r"""#!/bin/sh
case "$*" in
    'fetch --no-tags https://github.com/yetone/magpie.git refs/tags/v*:refs/tags/v*') exit 0 ;;
    'tag --list v* --merged HEAD'|'tag --list v* --merged HEAD --sort=-v:refname')
        printf '%s\n' "$UPSTREAM_TAGS" ;;
    *) exit 99 ;;
esac
""",
        }.items():
            path = self.root / name
            path.write_text(code)
            path.chmod(0o700)

    def invoke(self, version="", publish="true", ref="refs/heads/devzeus",
               event="workflow_dispatch", upstream="", releases="", api_exit=0):
        output = self.root / "output"
        calls = self.root / "gh.calls"
        output.unlink(missing_ok=True)
        calls.unlink(missing_ok=True)
        env = {
            "PATH": os.pathsep.join((str(self.root), str(Path(sys.executable).parent), os.defpath)),
            "HOME": str(self.root), "GITHUB_OUTPUT": str(output),
            "GITHUB_REF": ref, "GITHUB_EVENT_NAME": event, "GITHUB_REPOSITORY": REPO,
            "REQUESTED_VERSION": version, "REQUESTED_RELEASE": publish,
            "UPSTREAM_TAGS": upstream, "RELEASE_TAGS": releases, "RELEASE_API_EXIT": str(api_exit),
        }
        result = subprocess.run(["bash", "-eo", "pipefail", "-c", self.script], cwd=self.root, env=env,
                                capture_output=True, text=True, timeout=10)
        return result, output.read_text() if output.exists() else "", calls.read_text() if calls.exists() else ""

    def test_dispatch_publication_requires_exact_branch_and_opt_in(self):
        for ref, publish in (("refs/heads/devzeus", "false"), ("refs/heads/main", "true"),
                             ("refs/heads/DevZeus", "true"), ("refs/tags/devzeus", "true")):
            with self.subTest(ref=ref, publish=publish):
                result, output, calls = self.invoke("v0.1.1234", publish=publish, ref=ref, api_exit=1)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(output, "version=0.1.1234\nrelease=no\n")
                self.assertEqual(calls, "")
        result, output, calls = self.invoke("v0.1.1234")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(output, "version=0.1.1234\nrelease=yes\n")
        self.assertIn("api --paginate", calls)
        self.assertIn(".draft == false and .prerelease == false", calls)

    def test_manual_components_must_be_canonical_and_fit_updater_int(self):
        limit = "9223372036854775807"
        for version in (f"{limit}.0.0", f"0.{limit}.0", f"0.0.{limit}"):
            with self.subTest(version=version):
                result, output, _ = self.invoke(version)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(output, f"version={version}\nrelease=yes\n")
        for version in ("00.1.2", "0.01.2", "0.1.02", "0.1.2.3", "0.1.2-rc1", "0.1.2\n",
                        "9223372036854775808.1.2", "0.9223372036854775808.2",
                        "0.1.9223372036854775808", "0.1." + "9" * 5000):
            with self.subTest(version=version[:40]):
                result, output, calls = self.invoke(version)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(output, "")
                self.assertEqual(calls, "")

    def test_reachable_and_published_tags_use_the_same_numeric_order(self):
        tags = "v0.1.10\nv0.1.9\nv0.1.99.1\nv0.1.099\nv0.1.9223372036854775808"
        published = "f-v0.1.9\nf-v0.1.099\nf-v0.1.9223372036854775808"
        for extra, decision in (("", "yes"), ("\nf-v0.1.10", "no"), ("\nf-v0.1.11", "no")):
            with self.subTest(extra=extra):
                result, output, _ = self.invoke(event="push", upstream=tags, releases=published + extra)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(output, f"version=0.1.10\nrelease={decision}\n")

    def test_empty_manual_build_uses_reachable_version_or_sha_fallback(self):
        for upstream, expected in (("v0.1.10", "version=0.1.10\n"), ("v0.1.10.1", "")):
            with self.subTest(upstream=upstream):
                result, output, calls = self.invoke(ref="refs/tags/devzeus", upstream=upstream)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(output, expected + "release=no\n")
                self.assertEqual(calls, "")

    def test_release_api_error_fails_publish_gate(self):
        result, output, calls = self.invoke("0.1.1234", api_exit=1)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(output, "")
        self.assertIn("api --paginate", calls)


class ReleaseFeedTest(unittest.TestCase):
    mac = "magpie-darwin-arm64.zip"
    linux = "magpie-linux-amd64"
    version = "0.1.1234"
    payloads = {mac: b"macOS app archive", linux: b"Linux app binary"}

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.dist = self.root / "dist"
        self.dist.mkdir()
        self.env = {
            "PATH": str(Path(sys.executable).parent) + os.pathsep + os.defpath,
            "HOME": str(self.root), "GIT_CONFIG_NOSYSTEM": "1",
            "VERSION": self.version, "REPO": REPO,
        }
        subprocess.run(["git", "init", "-q"], cwd=self.root, env=self.env, check=True, timeout=10)
        for name, content in self.payloads.items():
            (self.dist / name).write_bytes(content)

    def run_feed(self):
        workflow = Path(__file__).resolve().parents[1].joinpath(".github/workflows/fork-release.yml").read_text()
        step = workflow.split("\n      - name: latest.json\n", 1)[1].split("\n      - name: Release\n", 1)[0]
        script = textwrap.dedent(step.split("\n        run: |\n", 1)[1])
        return subprocess.run(
            ["bash", "-eo", "pipefail", "-c", script], cwd=self.root, env=self.env,
            capture_output=True, text=True, timeout=10,
        )

    def assert_refused(self, *names):
        result = self.run_feed()
        self.assertNotEqual(result.returncode, 0, result.stdout)
        for name in names:
            self.assertIn(name, result.stderr)
        self.assertFalse((self.dist / "latest.json").exists())
        self.assertFalse((self.dist / "notes.md").exists())

    def test_feed_records_both_supported_platforms(self):
        result = self.run_feed()
        self.assertEqual(result.returncode, 0, result.stderr)
        release = f"https://github.com/{REPO}/releases"
        tag = f"f-v{self.version}"
        notes = f"Первый релиз форка (официальная версия {self.version})."
        assets = {
            name: {"url": f"{release}/download/{tag}/{name}", "size": len(content),
                   "sha256": hashlib.sha256(content).hexdigest()}
            for name, content in self.payloads.items()
        }
        self.assertEqual(json.loads((self.dist / "latest.json").read_text()), {
            "version": self.version, "notes": notes, "url": f"{release}/tag/{tag}", "assets": assets,
        })
        self.assertEqual((self.dist / "notes.md").read_text(), f"# {tag}\n\n{notes}\n")

    def test_feed_refuses_missing_or_renamed_platform(self):
        wrong = {self.mac: "magpie-darwin-amd64.zip", self.linux: "magpie-linux-arm64"}
        for name, replacement in wrong.items():
            file = self.dist / name
            file.unlink()
            with self.subTest(missing=name):
                self.assert_refused(name)
            wrong_file = self.dist / replacement
            wrong_file.write_bytes(self.payloads[name])
            with self.subTest(renamed=replacement):
                self.assert_refused(name, replacement)
            wrong_file.unlink()
            file.write_bytes(self.payloads[name])

    def test_feed_refuses_extra_platform(self):
        unexpected = "magpie-windows-amd64.exe"
        (self.dist / unexpected).write_bytes(b"disabled platform")
        self.assert_refused(unexpected)

    def test_feed_refuses_empty_platform_file(self):
        (self.dist / self.linux).write_bytes(b"")
        self.assert_refused(self.linux)

    def test_feed_refuses_directory_as_platform_file(self):
        path = self.dist / self.linux
        path.unlink()
        path.mkdir()
        self.assert_refused(self.linux)

    def test_feed_refuses_symlink_as_platform_file(self):
        path = self.dist / self.linux
        path.unlink()
        path.symlink_to(self.dist / self.mac)
        self.assert_refused(self.linux)


if __name__ == "__main__":
    unittest.main()
