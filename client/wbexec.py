#!/usr/bin/env python3
"""Run a shell command in a WorkBuddy sandbox using only its share link.

Usage:
    python wbexec.py --url "$LINK" -- "uname -a && ls -la /workspace"
    python wbexec.py --url "$LINK" --cwd /workspace --timeout 60 --json -- "ls -la"

The share link is opened once to obtain the WorkBuddy gateway cookie
(__wb_rsc), then a JSON request is POSTed to /__exec on the same host.
"""

import argparse
import base64
import gzip
import hashlib
import http.cookiejar
import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request

DEFAULT_TIMEOUT = 120.0
USER_AGENT = "wbexec/0.3"
CONTENT_RANGE_RE = re.compile(r"^bytes\s+(\d+)-(\d+)/(\d+|\*)$", re.IGNORECASE)
CONTENT_RANGE_TOTAL_RE = re.compile(r"^bytes\s+\*/(\d+)$", re.IGNORECASE)


def _origin(url):
    parts = urllib.parse.urlsplit(url)
    if parts.scheme not in ("http", "https") or not parts.netloc:
        raise ValueError("share URL must start with http:// or https://")
    return "%s://%s" % (parts.scheme, parts.netloc)


def _decode_body(raw):
    return raw.decode("utf-8", errors="replace").strip()


def _post_json(opener, url, payload, timeout, token=None):
    data = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    headers = {
        "Content-Type": "application/json",
        "Accept": "application/json",
        "User-Agent": USER_AGENT,
    }
    if token:
        headers["X-Exec-Token"] = token
    req = urllib.request.Request(url, data=data, headers=headers, method="POST")
    with opener.open(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8"))


def _probe_capabilities(opener, origin, timeout, token):
    """Fetch protocol capabilities; old servers simply return an empty dict."""
    headers = {"Accept": "application/json", "User-Agent": USER_AGENT}
    if token:
        headers["X-Exec-Token"] = token
    url = origin + "/__capabilities"
    try:
        req = urllib.request.Request(url, headers=headers, method="GET")
        with opener.open(req, timeout=min(timeout, 10)) as resp:
            data = json.loads(resp.read(65536).decode("utf-8"))
        return data if isinstance(data, dict) else {}
    except Exception:
        return {}


def _supports_compressed_cmd(caps):
    if not isinstance(caps, dict):
        return False
    version = caps.get("protocol_version")
    if isinstance(version, int) and version >= 2:
        return True
    capabilities = caps.get("capabilities")
    return isinstance(capabilities, list) and "cmd_gzip_base64" in capabilities


def _file_sha256(path):
    digest = hashlib.sha256()
    with open(path, "rb") as f:
        while True:
            chunk = f.read(1024 * 1024)
            if not chunk:
                break
            digest.update(chunk)
    return digest.hexdigest()


def _upload_file(opener, origin, local, remote, timeout, token):
    size = os.path.getsize(local)
    sha256 = _file_sha256(local)
    url = origin + "/__upload?path=" + urllib.parse.quote(remote, safe="")
    headers = {
        "Content-Type": "application/octet-stream",
        "Accept": "application/json",
        "User-Agent": USER_AGENT,
        "Content-Length": str(size),
        "X-Upload-SHA256": sha256,
    }
    if token:
        headers["X-Exec-Token"] = token
    # Pass the open file object as urllib's body: http.client streams it in
    # blocks instead of loading the whole file into memory.
    with open(local, "rb") as f:
        req = urllib.request.Request(url, data=f, headers=headers, method="POST")
        with opener.open(req, timeout=timeout) as resp:
            return json.loads(resp.read().decode("utf-8"))


def _parse_content_range(value):
    if not value:
        return None
    match = CONTENT_RANGE_RE.match(value.strip())
    if not match:
        return None
    start = int(match.group(1))
    total = None if match.group(3) == "*" else int(match.group(3))
    return start, total


def _parse_content_range_total(value):
    if not value:
        return None
    match = CONTENT_RANGE_TOTAL_RE.match(value.strip())
    if not match:
        return None
    return int(match.group(1))


def _remove_quietly(path):
    try:
        os.unlink(path)
    except OSError:
        pass


def _download_file(opener, origin, remote, local, timeout, token, resume=True):
    url = origin + "/__download?path=" + urllib.parse.quote(remote, safe="")
    tmp = local + ".part"
    parent = os.path.dirname(os.path.abspath(local))
    if parent:
        os.makedirs(parent, exist_ok=True)
    if not resume:
        _remove_quietly(tmp)
    existing = os.path.getsize(tmp) if os.path.exists(tmp) else 0
    headers = {"User-Agent": USER_AGENT}
    if token:
        headers["X-Exec-Token"] = token
    if existing > 0:
        headers["Range"] = "bytes=%d-" % existing
    req = urllib.request.Request(url, headers=headers, method="GET")
    try:
        resp = opener.open(req, timeout=timeout)
    except urllib.error.HTTPError as exc:
        if exc.code == 416 and existing > 0:
            total = _parse_content_range_total(exc.headers.get("Content-Range"))
            if total is not None and total == existing:
                os.replace(tmp, local)
                return total, existing
            _remove_quietly(tmp)
        elif 400 <= exc.code < 500:
            _remove_quietly(tmp)
        raise

    with resp:
        status = getattr(resp, "status", None) or resp.getcode()
        expected_total = None
        if status == 206:
            parsed = _parse_content_range(resp.headers.get("Content-Range"))
            if parsed is None or parsed[0] != existing:
                _remove_quietly(tmp)
                raise IOError(
                    "server returned unexpected Content-Range: %s"
                    % resp.headers.get("Content-Range")
                )
            expected_total = parsed[1]
            mode = "ab"
            resumed_from = existing
        elif status == 200:
            existing = 0
            resumed_from = 0
            content_length = resp.headers.get("Content-Length")
            if content_length and content_length.isdigit():
                expected_total = int(content_length)
            mode = "wb"
        else:
            raise IOError("unexpected HTTP status %s" % status)

        written = existing
        try:
            with open(tmp, mode) as f:
                while True:
                    chunk = resp.read(65536)
                    if not chunk:
                        break
                    f.write(chunk)
                    written += len(chunk)
        except Exception:
            # Keep the partial .part file so the next run can resume from it.
            raise
        if expected_total is not None and written != expected_total:
            raise IOError(
                "download incomplete (%d of %d bytes); rerun to resume"
                % (written, expected_total)
            )
    os.replace(tmp, local)
    return written, resumed_from


def main(argv=None):
    for stream in (sys.stdout, sys.stderr):
        try:
            stream.reconfigure(encoding="utf-8", errors="replace")
        except Exception:
            pass

    parser = argparse.ArgumentParser(
        description="Execute a shell command in a WorkBuddy sandbox via its share link."
    )
    parser.add_argument(
        "--url",
        default=os.environ.get("WB_EXEC_URL") or "http://10.26.26.4:3000",
        help="EasyTier base URL (default http://10.26.26.4:3000) or WorkBuddy share link ($WB_EXEC_URL)",
    )
    parser.add_argument("--cwd", default=None, help="remote working directory")
    parser.add_argument(
        "--timeout",
        type=float,
        default=DEFAULT_TIMEOUT,
        help="remote command timeout in seconds (default: 120)",
    )
    parser.add_argument(
        "--env",
        action="append",
        default=[],
        metavar="KEY=VALUE",
        help="extra remote environment variable (repeatable)",
    )
    parser.add_argument(
        "--token",
        default=os.environ.get("WB_EXEC_TOKEN"),
        help="optional X-Exec-Token (default: $WB_EXEC_TOKEN)",
    )
    parser.add_argument("--json", action="store_true", help="print raw JSON response")
    parser.add_argument("--upload", metavar="LOCAL", help="upload a local file")
    parser.add_argument(
        "--remote", metavar="PATH", help="remote path for --upload/--download"
    )
    parser.add_argument("--download", metavar="REMOTE", help="download a remote file")
    parser.add_argument(
        "--export",
        action="append",
        default=[],
        metavar="REMOTE",
        help="export a remote directory/file as an archive (repeatable)",
    )
    parser.add_argument(
        "--format",
        default=None,
        help="archive format for --export: tar.zst, tar.gz or tar (server default: tar.gz)",
    )
    parser.add_argument(
        "--sync",
        metavar="REMOTE_PATH",
        help="sync a remote project directory (sandbox path); requires --sync-to or --sync-from",
    )
    parser.add_argument(
        "--sync-to",
        metavar="TARGET",
        help="push --sync directory to a remote address (local path, user@host:path, rsync://, ssh://, rclone remote:path, s3://, gs://, sftp://)",
    )
    parser.add_argument(
        "--sync-from",
        metavar="TARGET",
        help="pull from a remote address into the --sync directory",
    )
    parser.add_argument(
        "--sync-tool",
        choices=("auto", "rsync", "rclone"),
        default=None,
        help="sync backend (default: auto from the remote address)",
    )
    parser.add_argument(
        "--sync-delete",
        action="store_true",
        help="delete destination files missing from the source (default: keep them)",
    )
    parser.add_argument(
        "--sync-dry-run",
        action="store_true",
        help="report what would change without modifying files",
    )
    parser.add_argument(
        "--sync-exclude",
        action="append",
        default=[],
        metavar="PATTERN",
        help="exclude pattern for sync (repeatable)",
    )
    parser.add_argument(
        "--sync-config",
        metavar="FILE",
        help="rclone config file for configured rclone remotes",
    )
    parser.add_argument(
        "--sync-ssh-key",
        metavar="FILE",
        help="SSH private key for ssh://, user@host:path or sftp:// remotes",
    )
    parser.add_argument(
        "--sync-ssh-port",
        type=int,
        default=None,
        metavar="PORT",
        help="SSH port for ssh://, user@host:path or sftp:// remotes",
    )
    parser.add_argument(
        "--output", metavar="LOCAL", help="local output path for --download/--export"
    )
    parser.add_argument(
        "--no-resume",
        action="store_true",
        help="discard an existing .part file before downloading",
    )
    parser.add_argument(
        "command",
        nargs=argparse.REMAINDER,
        help='shell command string, e.g. -- "ls -la /workspace"',
    )
    args = parser.parse_args(argv)

    if not args.url:
        parser.error("--url or WB_SHARE_URL is required")
    if args.timeout <= 0:
        parser.error("--timeout must be positive")

    cmd_args = args.command
    if cmd_args and cmd_args[0] == "--":
        cmd_args = cmd_args[1:]
    command = " ".join(cmd_args).strip()
    if args.upload and args.download:
        parser.error("--upload and --download cannot be combined")
    if args.export and (args.upload or args.download):
        parser.error("--export cannot be combined with --upload/--download")
    if args.export and args.remote:
        parser.error("--remote cannot be combined with --export")
    if args.export and args.sync:
        parser.error("--sync cannot be combined with --export")
    sync_mode = bool(args.sync or args.sync_to or args.sync_from)
    sync_option_used = (
        args.sync_tool is not None
        or args.sync_delete
        or args.sync_dry_run
        or bool(args.sync_exclude)
        or args.sync_config is not None
        or args.sync_ssh_key is not None
        or args.sync_ssh_port is not None
    )
    if args.sync_to and args.sync_from:
        parser.error("--sync-to and --sync-from cannot be combined")
    if sync_mode:
        if not args.sync:
            parser.error("--sync-to/--sync-from require --sync")
        if not args.sync_to and not args.sync_from:
            parser.error("--sync requires --sync-to or --sync-from")
        if args.upload or args.download or args.export:
            parser.error("--sync cannot be combined with --upload/--download/--export")
        if args.remote:
            parser.error("--remote cannot be combined with --sync")
        if command:
            parser.error("a command cannot be combined with --sync")
        if args.sync_ssh_port is not None and not (1 <= args.sync_ssh_port <= 65535):
            parser.error("--sync-ssh-port must be between 1 and 65535")
    else:
        if sync_option_used:
            parser.error("--sync-* options require --sync")
        if args.upload or args.download or args.export:
            if command:
                parser.error("a command cannot be combined with --upload/--download/--export")
        elif not command:
            parser.error("a command is required after --")
    if args.format and not args.export:
        parser.error("--format requires --export")

    env_extra = {}
    for item in args.env:
        if "=" not in item:
            parser.error("--env must be KEY=VALUE")
        key, value = item.split("=", 1)
        if not key:
            parser.error("--env key must not be empty")
        env_extra[key] = value

    try:
        origin = _origin(args.url)
    except ValueError as exc:
        print("wbexec: %s" % exc, file=sys.stderr)
        return 2

    jar = http.cookiejar.CookieJar()
    opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(jar))
    base_headers = {"User-Agent": USER_AGENT}

    # Direct EasyTier/3000 URLs need no share-link cookie; only open the
    # WorkBuddy share link first when a ?sharecode= is present.
    if "sharecode=" in args.url:
        try:
            req = urllib.request.Request(args.url, headers=base_headers, method="GET")
            with opener.open(req, timeout=30) as resp:
                resp.read()
        except urllib.error.HTTPError as exc:
            body = _decode_body(exc.read(4096))
            if not len(jar):
                print(
                    "wbexec: opening share link failed: HTTP %s %s" % (exc.code, body[:300]),
                    file=sys.stderr,
                )
                return 1
        except Exception as exc:
            print("wbexec: opening share link failed: %s" % exc, file=sys.stderr)
            return 1

    if args.sync:
        direction = "push" if args.sync_to else "pull"
        remote_target = args.sync_to if args.sync_to else args.sync_from
        payload = {
            "path": args.sync,
            "remote": remote_target,
            "direction": direction,
        }
        if args.sync_tool:
            payload["tool"] = args.sync_tool
        if args.sync_delete:
            payload["delete"] = True
        if args.sync_dry_run:
            payload["dry_run"] = True
        if args.sync_exclude:
            payload["exclude"] = list(args.sync_exclude)
        if args.sync_config:
            payload["config"] = args.sync_config
        if args.sync_ssh_key:
            payload["ssh_key"] = args.sync_ssh_key
        if args.sync_ssh_port is not None:
            payload["ssh_port"] = args.sync_ssh_port
        try:
            response = _post_json(
                opener,
                origin + "/__sync",
                payload,
                timeout=args.timeout + 15,
                token=args.token,
            )
        except urllib.error.HTTPError as exc:
            body = _decode_body(exc.read(8192))
            try:
                message = json.loads(body).get("error", body)
            except Exception:
                message = body[:500]
            print("wbexec: HTTP %s: %s" % (exc.code, message), file=sys.stderr)
            return 1
        except Exception as exc:
            print("wbexec: sync request failed: %s" % exc, file=sys.stderr)
            return 1
        if not isinstance(response, dict) or not response.get("ok"):
            message = response.get("error") if isinstance(response, dict) else None
            print("wbexec: %s" % (message or "unexpected sync response"), file=sys.stderr)
            return 1
        if args.json:
            print(json.dumps(response, ensure_ascii=False, indent=2))
            return 0
        summary = response.get("summary") or {}
        parts = []
        if summary.get("files"):
            parts.append("%d files" % summary["files"])
        if summary.get("transferred_files"):
            parts.append("%d transferred" % summary["transferred_files"])
        if summary.get("created"):
            parts.append("%d created" % summary["created"])
        if summary.get("deleted"):
            parts.append("%d deleted" % summary["deleted"])
        transferred = summary.get("transferred_bytes") or 0
        total = summary.get("total_bytes") or 0
        if transferred:
            parts.append("%d bytes transferred" % transferred)
        if total:
            parts.append("%d bytes total" % total)
        detail = ", ".join(parts) if parts else "no changes reported"
        verb = "sync dry-run" if response.get("dry_run") else "synced"
        print(
            "%s %s (%s): %s -> %s"
            % (
                verb,
                response.get("direction"),
                response.get("tool"),
                response.get("path"),
                response.get("remote"),
            )
        )
        print("summary: %s" % detail)
        return 0

    if args.export:
        payload = {"paths": list(args.export)}
        if args.format:
            payload["format"] = args.format
        try:
            response = _post_json(
                opener,
                origin + "/__export",
                payload,
                timeout=args.timeout + 15,
                token=args.token,
            )
        except urllib.error.HTTPError as exc:
            body = _decode_body(exc.read(8192))
            try:
                message = json.loads(body).get("error", body)
            except Exception:
                message = body[:500]
            print("wbexec: HTTP %s: %s" % (exc.code, message), file=sys.stderr)
            return 1
        except Exception as exc:
            print("wbexec: export request failed: %s" % exc, file=sys.stderr)
            return 1
        if not isinstance(response, dict) or not response.get("path"):
            print("wbexec: unexpected export response", file=sys.stderr)
            return 1
        remote_archive = response["path"]
        local = args.output or os.path.basename(remote_archive.rstrip("/")) or "export"
        manifest_local = local + ".manifest.json"
        checksums_local = local + ".sha256"
        downloaded_manifest = None
        downloaded_checksums = None
        try:
            size, resumed_from = _download_file(
                opener,
                origin,
                remote_archive,
                local,
                timeout=args.timeout + 15,
                token=args.token,
                resume=not args.no_resume,
            )
            if response.get("manifest_path"):
                _download_file(
                    opener,
                    origin,
                    response["manifest_path"],
                    manifest_local,
                    timeout=args.timeout + 15,
                    token=args.token,
                    resume=False,
                )
                downloaded_manifest = manifest_local
            if response.get("checksums_path"):
                _download_file(
                    opener,
                    origin,
                    response["checksums_path"],
                    checksums_local,
                    timeout=args.timeout + 15,
                    token=args.token,
                    resume=False,
                )
                downloaded_checksums = checksums_local
        except urllib.error.HTTPError as exc:
            body = _decode_body(exc.read(8192))
            try:
                message = json.loads(body).get("error", body)
            except Exception:
                message = body[:500]
            print("wbexec: HTTP %s: %s" % (exc.code, message), file=sys.stderr)
            return 1
        except Exception as exc:
            print("wbexec: export download failed: %s" % exc, file=sys.stderr)
            return 1
        if args.json:
            result = dict(response)
            result.update({
                "ok": True,
                "local_path": local,
                "local_manifest_path": downloaded_manifest,
                "local_checksums_path": downloaded_checksums,
                "downloaded_size": size,
            })
            if resumed_from:
                result["resumed_from"] = resumed_from
            print(json.dumps(result, ensure_ascii=False, indent=2))
        else:
            print(
                "exported %s (%s bytes, %s files) -> %s"
                % (response.get("format"), response.get("size"), response.get("files"), local)
            )
            if resumed_from:
                print("downloaded %d bytes (resumed from %d)" % (size, resumed_from))
            if downloaded_manifest:
                print("manifest: %s" % downloaded_manifest)
            if downloaded_checksums:
                print("checksums: %s" % downloaded_checksums)
        return 0

    if args.upload:
        remote = args.remote or os.path.basename(args.upload)
        try:
            result = _upload_file(
                opener,
                origin,
                args.upload,
                remote,
                timeout=args.timeout + 15,
                token=args.token,
            )
        except urllib.error.HTTPError as exc:
            body = _decode_body(exc.read(8192))
            try:
                message = json.loads(body).get("error", body)
            except Exception:
                message = body[:500]
            print("wbexec: HTTP %s: %s" % (exc.code, message), file=sys.stderr)
            return 1
        except Exception as exc:
            print("wbexec: upload failed: %s" % exc, file=sys.stderr)
            return 1
        if args.json:
            print(json.dumps(result, ensure_ascii=False, indent=2))
        else:
            print("uploaded %s bytes -> %s" % (result.get("size"), result.get("path")))
        return 0

    if args.download:
        remote = args.remote or args.download
        local = args.output or os.path.basename(remote.rstrip("/")) or "download"
        try:
            size, resumed_from = _download_file(
                opener,
                origin,
                remote,
                local,
                timeout=args.timeout + 15,
                token=args.token,
                resume=not args.no_resume,
            )
        except urllib.error.HTTPError as exc:
            body = _decode_body(exc.read(8192))
            try:
                message = json.loads(body).get("error", body)
            except Exception:
                message = body[:500]
            print("wbexec: HTTP %s: %s" % (exc.code, message), file=sys.stderr)
            return 1
        except Exception as exc:
            print("wbexec: download failed: %s" % exc, file=sys.stderr)
            return 1
        if args.json:
            result = {"ok": True, "path": local, "size": size}
            if resumed_from:
                result["resumed_from"] = resumed_from
            print(json.dumps(result, ensure_ascii=False))
        elif resumed_from:
            print(
                "downloaded %d bytes -> %s (resumed from %d)"
                % (size, local, resumed_from)
            )
        else:
            print("downloaded %d bytes -> %s" % (size, local))
        return 0

    # WorkBuddy's share gateway sits behind Tencent Cloud WAF. When the server
    # advertises protocol v2 (cmd_gzip_base64), send the command compressed
    # directly; older servers fall back to the legacy shell wrapper.
    protocol = os.environ.get("WB_EXEC_PROTOCOL", "auto").strip().lower()
    use_v2 = False
    if protocol in ("v2", "2", "compressed"):
        use_v2 = True
    elif protocol not in ("legacy", "1", "shell"):
        caps = _probe_capabilities(opener, origin, 10, args.token)
        use_v2 = _supports_compressed_cmd(caps)
    payload = {"timeout": args.timeout}
    if use_v2:
        payload["cmd_gzip_base64"] = base64.b64encode(
            gzip.compress(command.encode("utf-8"))
        ).decode("ascii")
    else:
        b64 = base64.b64encode(gzip.compress(command.encode("utf-8"))).decode("ascii")
        payload["cmd"] = "echo %s | base64 -d | gunzip | bash" % b64
    if args.cwd:
        payload["cwd"] = args.cwd
    if env_extra:
        payload["env"] = env_extra

    try:
        response = _post_json(
            opener,
            origin + "/__exec",
            payload,
            timeout=args.timeout + 15,
            token=args.token,
        )
    except urllib.error.HTTPError as exc:
        body = _decode_body(exc.read(8192))
        try:
            parsed = json.loads(body)
            message = parsed.get("error", body)
        except Exception:
            message = body[:500]
        print("wbexec: HTTP %s: %s" % (exc.code, message), file=sys.stderr)
        return 1
    except Exception as exc:
        print("wbexec: request failed: %s" % exc, file=sys.stderr)
        return 1

    if not isinstance(response, dict):
        print("wbexec: unexpected response", file=sys.stderr)
        return 1

    if args.json:
        print(json.dumps(response, ensure_ascii=False, indent=2))
    else:
        if response.get("stdout"):
            sys.stdout.write(response["stdout"])
        if response.get("stderr"):
            sys.stderr.write(response["stderr"])
        truncated = response.get("truncated") or {}
        if truncated.get("stdout"):
            print("\n[wbexec] stdout truncated", file=sys.stderr)
        if truncated.get("stderr"):
            print("\n[wbexec] stderr truncated", file=sys.stderr)
        if response.get("timed_out"):
            print(
                "\n[wbexec] remote command timed out after %ss" % args.timeout,
                file=sys.stderr,
            )

    exit_code = response.get("exit_code", 1)
    if not isinstance(exit_code, int):
        return 1
    if exit_code < 0:
        exit_code = 128 + abs(exit_code)
    return exit_code


if __name__ == "__main__":
    sys.exit(main())
