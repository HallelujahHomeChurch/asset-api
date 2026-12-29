#!/usr/bin/env python3
"""Exercise release admission without GitHub, registry, or cloud credentials."""
import importlib.util
import json
from pathlib import Path
import unittest
from unittest.mock import patch

SPEC = importlib.util.spec_from_file_location("resolver", Path(__file__).with_name("resolve-release-ci.py"))
resolver = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(resolver)
REPO = "HallelujahHomeChurch/asset-api"
COMMIT, HEAD, PARENT, TESTED, TREE = (letter * 40 for letter in "abcde")


class AdmissionTests(unittest.TestCase):
    def setUp(self):
        self.pr = {"merged_at": "now", "merge_commit_sha": COMMIT, "head": {"sha": HEAD},
                   "base": {"ref": "main", "repo": {"full_name": REPO}}}
        self.run = {"id": 101, "run_attempt": 1, "path": ".github/workflows/ci.yml", "conclusion": "success", "head_sha": HEAD,
                    "head_repository": {"full_name": REPO}, "event": "pull_request", "head_branch": "feature"}
        self.jobs = [{"name": name, "conclusion": "success"} for name in ("agent_docs", "verify", "tests", "images", "image-transport")]
        self.artifacts = [{"name": f"{name}-{TESTED}-101-1", "expired": False, "id": index} for index, name in enumerate(("release-images", "data-governance", "member-media"), 201)]
        self.snapshot = {"tree": {"sha": TREE}, "parents": [{"sha": PARENT}, {"sha": HEAD}]}
        self.prs = [self.pr]

    def api(self, repo, path):
        self.assertEqual(repo, REPO)
        if path.startswith("commits/"):
            return self.prs
        if path.startswith("actions/workflows/"):
            runs = [self.run] if f"head_sha={self.run['head_sha']}" in path else []
            return {"total_count": len(runs), "workflow_runs": runs}
        if path.endswith("jobs?filter=latest&per_page=100"):
            return {"total_count": len(self.jobs), "jobs": self.jobs}
        if path.endswith("artifacts?per_page=100"):
            return {"total_count": len(self.artifacts), "artifacts": self.artifacts}
        if path == f"git/commits/{TESTED}":
            return self.snapshot
        self.fail(f"unexpected API path: {path}")

    def resolve(self, required_run=None):
        with patch.object(resolver, "api", side_effect=self.api):
            return resolver.resolve(REPO, COMMIT, TREE, PARENT, required_run=required_run)

    def test_exact_merged_pr(self):
        self.assertEqual(self.resolve(), (101, TESTED, 201, 202, 203))

    def test_manual_main_ci(self):
        self.prs = []
        self.run.update(head_sha=COMMIT, event="workflow_dispatch", head_branch="main")
        self.artifacts = [{"name": f"{name}-{COMMIT}-101-1", "expired": False, "id": index} for index, name in enumerate(("release-images", "data-governance", "member-media"), 201)]
        self.assertEqual(self.resolve(), (101, COMMIT, 201, 202, 203))
        self.run["head_branch"] = "feature"
        with self.assertRaises(ValueError):
            self.resolve()

    def test_stale_tree_and_parent(self):
        self.snapshot["tree"]["sha"] = HEAD
        with self.assertRaises(ValueError):
            self.resolve()
        self.snapshot["tree"]["sha"] = TREE
        self.snapshot["parents"][0]["sha"] = HEAD
        with self.assertRaises(ValueError):
            self.resolve()

    def test_skipped_or_failed_check(self):
        for conclusion in ("skipped", "failure"):
            self.jobs[1]["conclusion"] = conclusion
            with self.assertRaises(ValueError):
                self.resolve()

    def test_missing_expired_or_ambiguous_artifact(self):
        self.artifacts[0]["expired"] = True
        with self.assertRaises(ValueError):
            self.resolve()
        self.artifacts[0]["expired"] = False
        self.artifacts.append(dict(self.artifacts[0]))
        with self.assertRaises(ValueError):
            self.resolve()

    def test_media_required(self):
        self.artifacts.pop()
        with self.assertRaises(ValueError):
            self.resolve()

    def test_recovery_requires_original_run(self):
        self.assertEqual(self.resolve(required_run=101), (101, TESTED, 201, 202, 203))
        with self.assertRaises(ValueError):
            self.resolve(required_run=102)

    def test_previous_attempt_artifacts_rejected(self):
        self.run['run_attempt'] = 2
        with self.assertRaises(ValueError):
            self.resolve()

    def test_unmerged_or_untrusted_run(self):
        self.pr["merged_at"] = None
        with self.assertRaises(ValueError):
            self.resolve()
        self.pr["merged_at"] = "now"
        self.run["head_repository"]["full_name"] = "fork/account-api"
        with self.assertRaises(ValueError):
            self.resolve()


class RegistryConfigTests(unittest.TestCase):
    def test_remote_config_must_match_scanned_archive(self):
        spec = importlib.util.spec_from_file_location("published", Path(__file__).with_name("verify-published-image.py"))
        published = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(published)
        image = "alive.azurecr.io/alive/asset-api@sha256:" + "a" * 64
        config = "sha256:" + "b" * 64
        with patch.object(published.subprocess, "check_output", return_value=json.dumps({"config": {"digest": config}})):
            published.verify(image, config)
            with self.assertRaises(ValueError):
                published.verify(image, "sha256:" + "c" * 64)
        with self.assertRaises(ValueError):
            published.verify("alive.azurecr.io/alive/asset-api:latest", config)


if __name__ == "__main__":
    unittest.main()
