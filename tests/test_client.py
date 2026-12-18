#!/usr/bin/env python3
"""Unit tests for client/wbexec.py (cross-platform, local mock server)."""

import base64
import gzip
import hashlib
import json
import os
import subprocess
import sys
import tempfile
import threading
import unittest
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
CLIENT = REPO / "client" / "wbexec.py"


class MockHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def _json(self, status, payload):
        raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        server = self.server
        if self.path == "/__capabilities":
            if server.capabilities is None:
                self._json(404, {"ok": False, "error": "not found"})
            else:
                self._json(200, server.capabilities)
            return
        if self.path.startswith("/__download"):
            self._handle_download()
            return
        self._json(404, {"ok": False, "error": "not found"})

    def _handle_download(self):
        server = self.server
        parsed = urllib.parse.urlsplit(self.path)
        remote_path = (urllib.parse.parse_qs(parsed.query).get("path") or [""])[0]
        server.download_paths.append(remote_path)
        if remote_path in server.download_fail_paths:
            self._json(404, {"ok": False, "error": "file not found"})
            return
        data = server.download_files.get(remote_path, server.download_data)
        total = len(data)
        range_header = self.headers.get("Range")
        if range_header:
            if not range_header.startswith("bytes=") or not range_header.endswith("-"):
                self._json(400, {"ok": False, "error": "bad range"})
                return
            start = int(range_header[len("bytes="):-1])
            if start >= total:
                self.send_response(416)
                self.send_header("Content-Range", "bytes */%d" % total)
                self.send_header("Content-Length", "0")
                self.end_headers()
                return
            body = data[start:]
            self.send_response(206)
            self.send_header("Content-Range", "bytes %d-%d/%d" % (start, total - 1, total))
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            server.requests.append(("download", start))
            return
        server.requests.append(("download", 0))
        if server.interrupt_download:
            server.interrupt_download = False
            half = total // 2
            self.send_response(200)
            self.send_header("Content-Length", str(total))
            self.end_headers()
            self.wfile.write(data[:half])
            self.wfile.flush()
            self.close_connection = True
            try:
                self.connection.shutdown(2)
            except OSError:
                pass
            return
        self.send_response(200)
        self.send_header("Content-Length", str(total))
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self):
        server = self.server
        length = int(self.headers.get("Content-Length", "0") or "0")
        parsed_path = urllib.parse.urlsplit(self.path).path
        if parsed_path in ("/__export", "/export"):
            raw = self.rfile.read(length)
            try:
                payload = json.loads(raw.decode("utf-8"))
            except ValueError:
                self._json(400, {"ok": False, "error": "invalid json"})
                return
            server.last_payload = payload
            if server.export_error:
                status, message = server.export_error
                self._json(status, {"ok": False, "error": message})
                return
            if not server.export_response:
                self._json(500, {"ok": False, "error": "no export configured"})
                return
            self._json(200, server.export_response)
            return
        if self.path.startswith("/__upload"):
            digest = hashlib.sha256()
            remaining = length
            chunks = []
            while remaining > 0:
                chunk = self.rfile.read(min(65536, remaining))
                if not chunk:
                    break
                remaining -= len(chunk)
                digest.update(chunk)
                if server.capture_upload:
                    chunks.append(chunk)
            received_sha = digest.hexdigest()
            server.upload_sha_header = self.headers.get("X-Upload-SHA256")
            server.upload_size = length - remaining
            if server.capture_upload:
                server.upload_data = b"".join(chunks)
            if remaining != 0:
                self._json(400, {"ok": False, "error": "truncated"})
                return
            if server.upload_sha_header and server.upload_sha_header != received_sha:
                self._json(400, {"ok": False, "error": "checksum mismatch"})
                return
            self._json(200, {
                "ok": True,
                "path": self.path,
                "size": server.upload_size,
                "sha256": received_sha,
            })
            return

        raw = self.rfile.read(length)
        try:
            payload = json.loads(raw.decode("utf-8"))
        except ValueError:
            self._json(400, {"ok": False, "error": "invalid json"})
            return
        server.last_payload = payload
        if "cmd_gzip_base64" in payload:
            try:
                decoded = gzip.decompress(
                    base64.b64decode(payload["cmd_gzip_base64"].encode("ascii"))
                ).decode("utf-8")
            except Exception as exc:
                self._json(400, {"ok": False, "error": "bad compressed cmd: %s" % exc})
                return
            server.last_command = decoded
            self._json(200, {
                "ok": True,
                "exit_code": 0,
                "stdout": decoded,
                "stderr": "",
                "timed_out": False,
                "truncated": {},
            })
            return
        if "cmd" in payload:
            server.last_command = payload["cmd"]
            self._json(200, {
                "ok": True,
                "exit_code": 0,
                "stdout": "legacy-ok",
                "stderr": "",
                "timed_out": False,
                "truncated": {},
            })
            return
        self._json(400, {"ok": False, "error": "missing cmd"})


class ClientTests(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix="wbclient-test-"))
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), MockHandler)
        self.server.capabilities = {
            "ok": True,
            "service": "workbuddy-exec",
            "version": "1.2.0",
            "protocol_version": 2,
            "capabilities": ["cmd_gzip_base64", "upload_sha256", "download_range"],
        }
        self.server.requests = []
        self.server.last_payload = None
        self.server.last_command = None
        self.server.download_data = b""
        self.server.download_files = {}
        self.server.download_paths = []
        self.server.download_fail_paths = set()
        self.server.interrupt_download = False
        self.server.export_response = None
        self.server.export_error = None
        self.server.capture_upload = True
        self.server.upload_data = b""
        self.server.upload_sha_header = None
        self.server.upload_size = 0
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.base_url = "http://127.0.0.1:%d" % self.server.server_address[1]

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()
        import shutil
        shutil.rmtree(self.tmp, ignore_errors=True)

    def run_client(self, args, env=None, cwd=None):
        full_env = os.environ.copy()
        full_env.pop("WB_EXEC_PROTOCOL", None)
        full_env.pop("WB_EXEC_TOKEN", None)
        if env:
            full_env.update(env)
        return subprocess.run(
            [sys.executable, str(CLIENT), "--url", self.base_url, *args],
            env=full_env,
            cwd=str(cwd) if cwd else None,
            text=True,
            encoding="utf-8",
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            timeout=30,
        )

    def test_exec_uses_compressed_protocol_when_supported(self):
        command = "printf '你好，世界'"
        result = self.run_client(["--", command])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.server.last_command, command)
        self.assertIn("cmd_gzip_base64", self.server.last_payload)
        self.assertNotIn("cmd", self.server.last_payload)
        self.assertEqual(result.stdout, command)

    def test_exec_falls_back_to_legacy_cmd_on_old_server(self):
        self.server.capabilities = None
        result = self.run_client(["--", "echo hi"])
        self.assertEqual(result.returncode, 0, result.stderr)
        payload = self.server.last_payload
        self.assertIn("cmd", payload)
        self.assertNotIn("cmd_gzip_base64", payload)
        self.assertIn("base64 -d | gunzip | bash", payload["cmd"])
        self.assertEqual(result.stdout, "legacy-ok")

    def test_exec_protocol_env_override(self):
        result = self.run_client(["--", "echo forced"], env={"WB_EXEC_PROTOCOL": "legacy"})
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("cmd", self.server.last_payload)
        self.assertNotIn("cmd_gzip_base64", self.server.last_payload)

    def test_upload_streams_and_sends_checksum(self):
        local = self.tmp / "payload.bin"
        data = os.urandom(1024 * 1024 + 123)
        local.write_bytes(data)
        result = self.run_client([
            "--upload", str(local), "--remote", "nested/payload.bin", "--json",
        ])
        self.assertEqual(result.returncode, 0, result.stderr)
        response = json.loads(result.stdout)
        self.assertTrue(response["ok"])
        self.assertEqual(self.server.upload_size, len(data))
        self.assertEqual(self.server.upload_data, data)
        self.assertEqual(self.server.upload_sha_header, hashlib.sha256(data).hexdigest())
        self.assertEqual(response["sha256"], hashlib.sha256(data).hexdigest())

    def test_download_resumes_after_interruption(self):
        data = bytes((i % 251) for i in range(300 * 1024))
        self.server.download_data = data
        self.server.interrupt_download = True
        local = self.tmp / "out" / "file.bin"
        first = self.run_client(["--download", "remote/file.bin", "--output", str(local)])
        self.assertNotEqual(first.returncode, 0)
        part = local.with_name(local.name + ".part")
        self.assertTrue(part.exists(), "interrupted download must keep .part for resume")
        self.assertFalse(local.exists(), "partial download must not be renamed into place")
        resume_offset = part.stat().st_size
        self.assertGreater(resume_offset, 0)

        second = self.run_client(["--download", "remote/file.bin", "--output", str(local)])
        self.assertEqual(second.returncode, 0, second.stderr)
        self.assertEqual(local.read_bytes(), data)
        self.assertFalse(part.exists())
        self.assertIn(("download", 0), self.server.requests)
        self.assertIn(("download", resume_offset), self.server.requests)

    def test_download_no_resume_restarts_from_zero(self):
        data = b"0123456789" * 2048
        self.server.download_data = data
        local = self.tmp / "file.bin"
        part = self.tmp / "file.bin.part"
        part.write_bytes(b"stale-prefix")
        result = self.run_client([
            "--download", "file.bin", "--output", str(local), "--no-resume",
        ])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(local.read_bytes(), data)
        self.assertFalse(part.exists())


    def test_export_downloads_archive_manifest_and_checksums(self):
        archive = b"archive-content" * 100
        manifest = json.dumps({"schema": 1, "entries": []}).encode()
        checksums = (hashlib.sha256(archive).hexdigest() + "  proj.tar.gz\n").encode()
        self.server.export_response = {
            "ok": True,
            "path": "/state/packs/proj-20261219T000000Z.tar.gz",
            "format": "tar.gz",
            "size": len(archive),
            "sha256": hashlib.sha256(archive).hexdigest(),
            "manifest_path": "/state/packs/proj-20261219T000000Z.tar.gz.manifest.json",
            "checksums_path": "/state/packs/proj-20261219T000000Z.tar.gz.sha256",
            "files": 2,
        }
        self.server.download_files = {
            self.server.export_response["path"]: archive,
            self.server.export_response["manifest_path"]: manifest,
            self.server.export_response["checksums_path"]: checksums,
        }
        local = self.tmp / "out" / "proj.tar.gz"
        result = self.run_client([
            "--export", "/workspace/proj",
            "--export", "/workspace/etc",
            "--format", "tar.gz",
            "--output", str(local),
            "--json",
        ])
        self.assertEqual(result.returncode, 0, result.stderr)
        payload = self.server.last_payload
        self.assertEqual(payload, {
            "paths": ["/workspace/proj", "/workspace/etc"],
            "format": "tar.gz",
        })
        self.assertEqual(local.read_bytes(), archive)
        manifest_local = local.with_name(local.name + ".manifest.json")
        checksums_local = local.with_name(local.name + ".sha256")
        self.assertEqual(manifest_local.read_bytes(), manifest)
        self.assertEqual(checksums_local.read_bytes(), checksums)
        self.assertEqual(
            self.server.download_paths,
            [
                self.server.export_response["path"],
                self.server.export_response["manifest_path"],
                self.server.export_response["checksums_path"],
            ],
        )
        output = json.loads(result.stdout)
        self.assertTrue(output["ok"])
        self.assertEqual(output["local_path"], str(local))
        self.assertEqual(output["local_manifest_path"], str(manifest_local))
        self.assertEqual(output["local_checksums_path"], str(checksums_local))
        self.assertEqual(output["downloaded_size"], len(archive))

    def test_export_default_output_name(self):
        archive = b"zst-bytes"
        self.server.export_response = {
            "ok": True,
            "path": "/state/packs/proj-123.tar.zst",
            "format": "tar.zst",
            "size": len(archive),
            "sha256": hashlib.sha256(archive).hexdigest(),
            "manifest_path": "/state/packs/proj-123.tar.zst.manifest.json",
            "checksums_path": "/state/packs/proj-123.tar.zst.sha256",
        }
        self.server.download_files = {
            "/state/packs/proj-123.tar.zst": archive,
            "/state/packs/proj-123.tar.zst.manifest.json": b"{}",
            "/state/packs/proj-123.tar.zst.sha256": b"x",
        }
        result = self.run_client(["--export", "proj"], cwd=self.tmp)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.server.last_payload, {"paths": ["proj"]})
        local = self.tmp / "proj-123.tar.zst"
        self.assertEqual(local.read_bytes(), archive)
        self.assertIn("exported tar.zst", result.stdout)
        self.assertIn("manifest:", result.stdout)
        self.assertIn("checksums:", result.stdout)

    def test_export_error_and_sidecar_failure(self):
        self.server.export_error = (400, "paths must not overlap")
        result = self.run_client(["--export", "a", "--output", str(self.tmp / "x.tar.gz")])
        self.assertEqual(result.returncode, 1)
        self.assertIn("HTTP 400: paths must not overlap", result.stderr)
        self.assertFalse((self.tmp / "x.tar.gz").exists())

        archive = b"archive"
        self.server.export_error = None
        self.server.export_response = {
            "ok": True,
            "path": "/packs/x.tar.gz",
            "format": "tar.gz",
            "size": len(archive),
            "sha256": hashlib.sha256(archive).hexdigest(),
            "manifest_path": "/packs/x.tar.gz.manifest.json",
            "checksums_path": "/packs/x.tar.gz.sha256",
        }
        self.server.download_files = {"/packs/x.tar.gz": archive}
        self.server.download_fail_paths = {"/packs/x.tar.gz.manifest.json"}
        local = self.tmp / "x.tar.gz"
        result = self.run_client(["--export", "x", "--output", str(local)])
        self.assertEqual(result.returncode, 1)
        self.assertIn("HTTP 404: file not found", result.stderr)
        self.assertTrue(local.exists())

    def test_export_argument_validation(self):
        local = self.tmp / "f.txt"
        local.write_text("x", encoding="utf-8")
        result = self.run_client(["--upload", str(local), "--export", "a"])
        self.assertEqual(result.returncode, 2)
        self.assertIn("cannot be combined", result.stderr)
        result = self.run_client(["--export", "a", "--", "true"])
        self.assertEqual(result.returncode, 2)
        self.assertIn("cannot be combined", result.stderr)
        result = self.run_client(["--export", "a", "--remote", "b"])
        self.assertEqual(result.returncode, 2)
        self.assertIn("--remote", result.stderr)
        result = self.run_client(["--format", "tar.zst", "--", "true"])
        self.assertEqual(result.returncode, 2)
        self.assertIn("--format requires --export", result.stderr)


if __name__ == "__main__":
    unittest.main()
