#!/usr/bin/env python3
"""Admit a complete CI run for the exact merged tree and its scanned image."""
import json
import os
import re
import subprocess
import sys


SHA = re.compile(r"[0-9a-f]{40}")


def api(repo, path):
    return json.loads(subprocess.check_output(["gh", "api", f"repos/{repo}/{path}"]))


def git(*args):
    return subprocess.check_output(["git", *args], text=True).strip()


def resolve(repo, commit, tree, parent, required_run=None):
    pulls = api(repo, f"commits/{commit}/pulls?per_page=100")
    merged_heads = {pr["head"]["sha"] for pr in pulls
                    if pr.get("merged_at") and pr.get("merge_commit_sha") == commit
                    and pr["base"]["ref"] == "main" and pr["base"]["repo"]["full_name"] == repo}
    for head in sorted(merged_heads | {commit}):
        response = api(repo, f"actions/workflows/ci.yml/runs?head_sha={head}&status=success&per_page=100")
        if response["total_count"] > len(response["workflow_runs"]):
            raise ValueError("CI run history is incomplete")
        for run in response["workflow_runs"]:
            if (run.get("path") != ".github/workflows/ci.yml" or run.get("conclusion") != "success"
                    or run.get("head_sha") != head or (run.get("head_repository") or {}).get("full_name") != repo):
                continue
            manual = run["event"] == "workflow_dispatch" and head == commit and run["head_branch"] == "main"
            pull = run["event"] == "pull_request" and head in merged_heads
            if not (manual or pull):
                continue
            run_id = int(run["id"])
            if required_run is not None and run_id != required_run:
                continue
            jobs = api(repo, f"actions/runs/{run_id}/jobs?filter=latest&per_page=100")
            if jobs["total_count"] > len(jobs["jobs"]):
                continue
            required = {"agent_docs", "verify", "tests", "images", "image-transport"}
            for name in required.copy():
                matching = [job for job in jobs["jobs"] if job["name"] == name]
                if len(matching) == 1 and matching[0]["conclusion"] == "success":
                    required.remove(name)
            if required:
                continue
            response = api(repo, f"actions/runs/{run_id}/artifacts?per_page=100")
            if response["total_count"] > len(response["artifacts"]):
                continue
            artifacts = [artifact for artifact in response["artifacts"] if not artifact["expired"]]
            suffix = f"-{run_id}-{run['run_attempt']}"
            candidates = [artifact for artifact in artifacts if artifact["name"].startswith("release-images-") and artifact["name"].endswith(suffix)]
            if len(candidates) != 1:
                continue
            tested = candidates[0]["name"].removeprefix("release-images-").removesuffix(suffix)
            if not SHA.fullmatch(tested):
                continue
            manifests = [artifact for artifact in artifacts if artifact["name"] == f"data-governance-{tested}{suffix}"]
            media = [artifact for artifact in artifacts if artifact["name"] == f"member-media-{tested}{suffix}"]
            if len(manifests) != 1 or len(media) != 1:
                continue
            if manual and tested != commit:
                continue
            if pull:
                snapshot = api(repo, f"git/commits/{tested}")
                if (snapshot["tree"]["sha"] != tree or [p["sha"] for p in snapshot["parents"]] != [parent, head]):
                    continue
            return run_id, tested, int(candidates[0]["id"]), int(manifests[0]["id"]), int(media[0]["id"])
    raise ValueError("No complete CI image matches the merged tree. Run CI on main for this exact commit before releasing.")


def main():
    repo, commit = os.environ["GITHUB_REPOSITORY"], os.environ["GITHUB_SHA"]
    if os.environ["GITHUB_REF"] != "refs/heads/main" or git("rev-parse", "HEAD") != commit:
        raise ValueError("Release must use the checked-out main commit")
    # Historical recovery is admitted only by the release's owner-run proof.
    required_run = None
    if len(sys.argv) == 3:
        commit = sys.argv[1]
        required_run = int(sys.argv[2])
        if not SHA.fullmatch(commit):
            raise ValueError("invalid recovery commit")
    run, tested, image_id, governance_id, media_id = resolve(repo, commit, git("rev-parse", f"{commit}^{{tree}}"), git("rev-parse", f"{commit}^"), required_run)
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        output.write(f"run_id={run}\ntested_commit={tested}\nimage_artifact_id={image_id}\n")
        output.write(f"governance_artifact_id={governance_id}\nmedia_artifact_id={media_id}\n")
    print(f"CI run {run} verified merged commit {commit} via {tested}")


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, TypeError, subprocess.SubprocessError) as error:
        sys.exit(f"Release admission failed: {error}")
