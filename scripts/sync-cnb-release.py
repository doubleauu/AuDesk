#!/usr/bin/env python3
"""Create or update a CNB (cnb.cool) Release and upload assets via OpenAPI.

Uses Python standard library only so it runs cleanly on Linux/Windows CI runners
and local build machines without extra dependencies.
"""

from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import sys
import urllib.error
import urllib.parse
import urllib.request


API_BASE = "https://api.cnb.cool"


def _build_opener(no_proxy: bool) -> urllib.request.OpenerDirector:
    if no_proxy:
        return urllib.request.build_opener(urllib.request.ProxyHandler({}))
    return urllib.request.build_opener()


def _api_request(
    opener: urllib.request.OpenerDirector,
    token: str,
    method: str,
    url: str,
    payload: dict | None = None,
    timeout: int = 60,
) -> tuple[int, dict | list | str]:
    headers = {
        "Authorization": f"Bearer {token}",
        "Accept": "application/json",
        "User-Agent": "audesk-cnb-sync/1.0",
    }
    data = None
    if payload is not None:
        data = json.dumps(payload).encode("utf-8")
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with opener.open(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            if not raw.strip():
                return resp.status, {}
            try:
                return resp.status, json.loads(raw)
            except json.JSONDecodeError:
                return resp.status, raw
    except urllib.error.HTTPError as exc:
        err_body = exc.read().decode("utf-8", errors="replace")
        return exc.code, err_body


def ensure_release(
    opener: urllib.request.OpenerDirector,
    token: str,
    repo: str,
    tag: str,
    title: str,
    body: str,
    target_commitish: str,
    prerelease: bool,
    make_latest: str,
) -> dict:
    encoded_tag = urllib.parse.quote(tag, safe="")
    tag_url = f"{API_BASE}/{repo}/-/releases/tags/{encoded_tag}"
    status, data = _api_request(opener, token, "GET", tag_url)
    if status == 200 and isinstance(data, dict) and data.get("id"):
        release_id = data["id"]
        patch_url = f"{API_BASE}/{repo}/-/releases/{release_id}"
        patch_payload = {
            "name": title,
            "body": body,
            "prerelease": prerelease,
            "make_latest": make_latest,
        }
        p_status, p_data = _api_request(opener, token, "PATCH", patch_url, patch_payload)
        if p_status in (200, 201) and isinstance(p_data, dict):
            return p_data
        # Fall back to existing record if PATCH is unsupported on some fields.
        return data

    create_url = f"{API_BASE}/{repo}/-/releases"
    payload = {
        "tag_name": tag,
        "name": title,
        "body": body,
        "draft": False,
        "prerelease": prerelease,
        "make_latest": make_latest,
    }
    if target_commitish:
        payload["target_commitish"] = target_commitish
    c_status, c_data = _api_request(opener, token, "POST", create_url, payload)
    if c_status not in (200, 201) or not isinstance(c_data, dict) or not c_data.get("id"):
        raise RuntimeError(f"Failed to create CNB release {tag} (HTTP {c_status}): {c_data}")
    return c_data


def upload_asset(
    opener: urllib.request.OpenerDirector,
    token: str,
    repo: str,
    release_id: str,
    file_path: Path,
    overwrite: bool = True,
) -> None:
    size = file_path.stat().st_size
    req_url = f"{API_BASE}/{repo}/-/releases/{release_id}/asset-upload-url"
    status, info = _api_request(
        opener,
        token,
        "POST",
        req_url,
        {"asset_name": file_path.name, "size": size, "overwrite": overwrite},
    )
    if status not in (200, 201) or not isinstance(info, dict):
        raise RuntimeError(f"Failed to get upload URL for {file_path.name} (HTTP {status}): {info}")

    upload_url = info.get("upload_url")
    verify_url = info.get("verify_url")
    if not upload_url or not verify_url:
        raise RuntimeError(f"Unexpected CNB upload URL payload for {file_path.name}: {info}")

    raw_bytes = file_path.read_bytes()
    put_req = urllib.request.Request(
        upload_url,
        data=raw_bytes,
        headers={
            "Content-Type": "application/octet-stream",
            "Content-Length": str(len(raw_bytes)),
        },
        method="PUT",
    )
    try:
        with opener.open(put_req, timeout=300) as put_resp:
            if put_resp.status not in (200, 201, 204):
                raise RuntimeError(f"PUT upload failed for {file_path.name}: HTTP {put_resp.status}")
    except urllib.error.HTTPError as exc:
        err = exc.read().decode("utf-8", errors="replace")
        raise RuntimeError(f"PUT upload failed for {file_path.name} (HTTP {exc.code}): {err}") from None

    v_status, v_data = _api_request(opener, token, "POST", verify_url, timeout=120)
    if v_status not in (200, 201, 204):
        raise RuntimeError(f"Verify upload failed for {file_path.name} (HTTP {v_status}): {v_data}")


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description="Sync a Release and assets to CNB (cnb.cool).")
    parser.add_argument("--repo", default="doubleauu/AuDesk", help="CNB repository slug (owner/repo)")
    parser.add_argument("--tag", required=True, help="Release tag name")
    parser.add_argument("--title", default="", help="Release title (defaults to tag)")
    parser.add_argument("--body", default="", help="Release notes body")
    parser.add_argument("--body-file", default="", help="Read release notes body from UTF-8 file")
    parser.add_argument("--target", default="", help="Target branch/commit if tag must be created")
    parser.add_argument("--prerelease", action="store_true", help="Mark release as prerelease")
    parser.add_argument("--make-latest", choices=("true", "false", "legacy"), default="true")
    parser.add_argument("--token-file", default="", help="Read CNB token from a protected file")
    parser.add_argument("--no-proxy", action="store_true", help="Bypass environment HTTP/HTTPS proxies")
    parser.add_argument("files", nargs="*", help="Asset file paths to upload")
    args = parser.parse_args(argv)

    token = os.environ.get("CNB_TOKEN", "").strip()
    if not token and args.token_file:
        token = Path(args.token_file).read_text(encoding="utf-8").strip()
    if not token:
        print("CNB token is required via CNB_TOKEN env var or --token-file.", file=sys.stderr)
        return 1

    body = args.body
    if args.body_file:
        body = Path(args.body_file).read_text(encoding="utf-8")
    title = args.title or f"AuDesk {args.tag}"

    opener = _build_opener(args.no_proxy)
    release = ensure_release(
        opener=opener,
        token=token,
        repo=args.repo,
        tag=args.tag,
        title=title,
        body=body,
        target_commitish=args.target,
        prerelease=args.prerelease,
        make_latest=args.make_latest,
    )
    release_id = str(release["id"])
    print(f"CNB release ready: {args.repo}@{args.tag} (id={release_id})")

    for raw_path in args.files:
        p = Path(raw_path)
        if not p.is_file():
            raise FileNotFoundError(f"Asset not found: {p}")
        upload_asset(opener, token, args.repo, release_id, p, overwrite=True)
        print(f"Uploaded asset: {p.name} ({p.stat().st_size} bytes)")

    return 0


if __name__ == "__main__":
    try:
        raise SystemExit(main(sys.argv[1:]))
    except Exception as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        raise SystemExit(1)
