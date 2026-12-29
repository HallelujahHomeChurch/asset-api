#!/usr/bin/env python3
"""Compare the published immutable runtime image with its scanned config."""
import json
import re
import subprocess
import sys


def verify(reference, expected):
    if not re.fullmatch(r"alive\.azurecr\.io/alive/asset-(?:api|scan|recording)@sha256:[0-9a-f]{64}", reference) or not re.fullmatch(r"sha256:[0-9a-f]{64}", expected):
        raise ValueError("invalid immutable image identity")
    def inspect(ref):
        return json.loads(subprocess.check_output(["docker", "buildx", "imagetools", "inspect", "--raw", ref]))
    manifest = inspect(reference)
    if "manifests" in manifest:
        entries = manifest["manifests"]
        runtime = [entry for entry in entries if entry.get("platform") == {"os": "linux", "architecture": "amd64"}]
        if len(runtime) != 1:
            raise ValueError("serving index must contain exactly one linux/amd64 image")
        digest = runtime[0].get("digest", "")
        seen = set()
        for entry in entries:
            value = entry.get("digest", "")
            if not re.fullmatch(r"sha256:[0-9a-f]{64}", value) or value in seen:
                raise ValueError("invalid or duplicate index digest")
            seen.add(value)
            if entry is not runtime[0] and (entry.get("platform") != {"os": "unknown", "architecture": "unknown"} or
                entry.get("annotations", {}).get("vnd.docker.reference.type") != "attestation-manifest" or
                entry.get("annotations", {}).get("vnd.docker.reference.digest") != digest):
                raise ValueError("unexpected serving index platform or attestation")
        manifest = inspect(reference.split("@", 1)[0] + "@" + digest)
    if "manifests" in manifest or manifest.get("config", {}).get("digest") != expected:
        raise ValueError("published runtime config differs from scanned image")


if __name__ == '__main__':
    verify(*sys.argv[1:])
