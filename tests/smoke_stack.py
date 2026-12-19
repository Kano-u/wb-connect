#!/usr/bin/env python3
"""WSL/Linux smoke test for wb-connect.

Requires: python3, nginx in PATH, built Go binaries in connect/bin/.
Starts one mock application upstream, loads a sample hooks file + routes.d
snippet, starts the real stack on high ports with a temp config, and asserts
control-plane, auth, header injection, Service Worker neutralisation and
application routing. It then exercises Phase A: reload with a new route,
failed reload keeping the old config, config version headers, pending status,
duplicate-route rejection, log rotation with SIGUSR1 reopen, and diagnostics.
"""

import base64
import gzip
import hashlib
import http.client
import io
import json
import os
import shutil
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
PUBLIC_PORT = 39000
WBEXEC_PORT = 39101
EDGE_PORT = 39102
WORKBENCH_PORT = 39103
APP_PORT = 39080
SANDBOX_HOST = "test.example"


class MockHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def _handle(self):
        length = int(self.headers.get("Content-Length", "0") or "0")
        body = self.rfile.read(length) if length else b""
        payload = {
            "service": "app",
            "method": self.command,
            "path": self.path,
            "headers": {k.lower(): v for k, v in self.headers.items()},
            "body": body.decode("utf-8", "replace"),
        }
        raw = json.dumps(payload).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(raw)

    do_GET = _handle
    do_POST = _handle
    do_PUT = _handle
    do_DELETE = _handle
    do_HEAD = _handle


def request(path, method="GET", headers=None, body=None):
    conn = http.client.HTTPConnection("127.0.0.1", PUBLIC_PORT, timeout=15)
    conn.request(method, path, body=body, headers=headers or {})
    resp = conn.getresponse()
    data = resp.read()
    result = (resp.status, dict(resp.getheaders()), data)
    conn.close()
    return result


def expect(condition, message):
    if not condition:
        raise AssertionError(message)


def header_value(headers, name):
    for key, value in headers.items():
        if key.lower() == name.lower():
            return value
    return None


def wait_for(predicate, timeout=3.0):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return True
        time.sleep(0.05)
    return False



def read_sse_event(resp):
    event, event_id, data_lines = "", "", []
    while True:
        raw = resp.readline()
        if not raw:
            if event or event_id or data_lines:
                return {"event": event, "id": event_id, "data": "\n".join(data_lines)}
            return None
        text = raw.decode("utf-8", "replace").rstrip("\r\n")
        if text == "":
            if event or event_id or data_lines:
                return {"event": event, "id": event_id, "data": "\n".join(data_lines)}
            continue
        if text.startswith(":"):
            continue
        field, _, value = text.partition(":")
        if value.startswith(" "):
            value = value[1:]
        if field == "event":
            event = value
        elif field == "id":
            event_id = value
        elif field == "data":
            data_lines.append(value)


def phase_b2_jobs(request, sse_conn_class):
    """B2: SSE live logs, resume offset and disconnect resilience via nginx."""
    status, _, data = request(
        "/__jobs", "POST", {"Content-Type": "application/json"},
        json.dumps({"cmd": "printf 'b2-start\n'; sleep 1.0; printf 'b2-end\n'"}).encode(),
    )
    expect(status == 200, "create B2 job failed: %s %s" % (status, data))
    job_id = json.loads(data)["id"]

    conn = sse_conn_class("127.0.0.1", PUBLIC_PORT, timeout=15)
    started = time.monotonic()
    conn.request("GET", "/__jobs/%s/logs?follow=1" % job_id)
    resp = conn.getresponse()
    expect(resp.status == 200, "SSE status=%s" % resp.status)
    expect("text/event-stream" in (resp.getheader("Content-Type") or ""),
           "SSE Content-Type wrong: %s" % resp.getheader("Content-Type"))
    first = read_sse_event(resp)
    expect(first and first["data"] == "b2-start\n" and first["id"] == "9",
           "unexpected first SSE event: %s" % first)
    expect(time.monotonic() - started < 0.8,
           "first SSE chunk was buffered until job finished (%.2fs)" % (time.monotonic() - started))
    second = read_sse_event(resp)
    expect(second and second["data"] == "b2-end\n", "unexpected second SSE event: %s" % second)
    end = read_sse_event(resp)
    expect(end and end["event"] == "end", "missing SSE end event: %s" % end)
    end_info = json.loads(end["data"])
    expect(end_info["status"] == "succeeded" and end_info["exit_code"] == 0 and end_info["offset"] == 16,
           "unexpected SSE end payload: %s" % end_info)
    conn.close()

    # Completed job replay/resume from offset.
    status, _, data = request("/__jobs/%s/logs?follow=1&offset=9" % job_id)
    expect(status == 200 and b"b2-start" not in data and b"b2-end" in data and b"event: end" in data,
           "SSE offset resume failed: %s %r" % (status, data))

    # Disconnect mid-stream: job keeps running, then reconnect with Last-Event-ID.
    status, _, data = request(
        "/__jobs", "POST", {"Content-Type": "application/json"},
        json.dumps({"cmd": "printf 'b2-one\n'; sleep 0.6; printf 'b2-two\n'"}).encode(),
    )
    job2 = json.loads(data)["id"]
    conn = sse_conn_class("127.0.0.1", PUBLIC_PORT, timeout=15)
    conn.request("GET", "/__jobs/%s/logs?follow=1" % job2)
    resp = conn.getresponse()
    first = read_sse_event(resp)
    expect(first and first["data"] == "b2-one\n", "unexpected disconnect test first event: %s" % first)
    conn.close()
    expect(wait_for(lambda: json.loads(request("/__jobs/" + job2)[2]).get("status") == "succeeded", timeout=5.0),
           "job did not continue after SSE client disconnect")
    status, _, data = request("/__jobs/%s/logs" % job2)
    expect(status == 200 and data == b"b2-one\nb2-two\n",
           "full log lost after disconnect: %r" % data)
    conn = sse_conn_class("127.0.0.1", PUBLIC_PORT, timeout=15)
    conn.request("GET", "/__jobs/%s/logs?follow=1" % job2, headers={"Last-Event-ID": first["id"]})
    resp = conn.getresponse()
    resumed = read_sse_event(resp)
    expect(resumed and resumed["data"] == "b2-two\n",
           "Last-Event-ID resume failed: %s" % resumed)
    end = read_sse_event(resp)
    expect(end and end["event"] == "end", "resume missing end event: %s" % end)
    conn.close()

    status, _, _ = request("/__jobs/%s/logs?follow=1&offset=bad" % job_id)
    expect(status == 400, "invalid SSE offset should be 400: %s" % status)


def phase_b1_jobs(tmp, request):
    """B1: async job API through nginx."""
    secret = "job-secret-value-913"
    status, _, data = request(
        "/__jobs", "POST", {"Content-Type": "application/json"},
        json.dumps({
            "cmd": "printf job-start-; sleep 0.2; printf job-end",
            "env": {"JOB_SECRET": secret},
        }).encode(),
    )
    expect(status == 200, "create job failed: %s %s" % (status, data))
    created = json.loads(data)
    expect(created["ok"] is True and created["id"].startswith("job-") and created["status"] == "queued",
           "unexpected create job response: %s" % created)
    job_id = created["id"]

    deadline = time.monotonic() + 5.0
    status, _, data = request("/__jobs/" + job_id)
    while time.monotonic() < deadline:
        if status == 200 and json.loads(data).get("status") in ("succeeded", "failed", "timed_out", "cancelled"):
            break
        time.sleep(0.05)
        status, _, data = request("/__jobs/" + job_id)
    else:
        raise AssertionError("job did not finish: %s %s" % (status, data))
    detail = json.loads(data)
    expect(status == 200 and detail["status"] == "succeeded" and detail["exit_code"] == 0,
           "job detail wrong: %s" % detail)
    expect(detail["cwd"] == str(tmp) and detail["started_at"] and detail["finished_at"],
           "job metadata incomplete: %s" % detail)
    expect(detail["output_path"].startswith(str(tmp / "state" / "jobs")),
           "job output path not under state/jobs: %s" % detail["output_path"])
    status, _, data = request("/__jobs/" + job_id + "/logs")
    expect(status == 200 and data == b"job-start-job-end", "job logs wrong: %s %r" % (status, data))

    status, _, data = request("/__jobs")
    listing = json.loads(data)
    expect(status == 200 and any(job["id"] == job_id for job in listing["jobs"]),
           "job missing from list: %s" % listing)
    expect(secret.encode() not in data, "job list leaked request env secret")

    status, _, data = request(
        "/__jobs", "POST", {"Content-Type": "application/json"},
        json.dumps({"cmd": "printf job-fail >&2; exit 9"}).encode(),
    )
    failed_id = json.loads(data)["id"]
    expect(wait_for(lambda: json.loads(request("/__jobs/" + failed_id)[2]).get("status") == "failed", timeout=5.0),
           "failing job did not reach failed")
    status, _, data = request("/__jobs/" + failed_id)
    failed = json.loads(data)
    expect(failed["exit_code"] == 9 and failed["timed_out"] is False, "failed job metadata wrong: %s" % failed)
    status, _, data = request("/__jobs/" + failed_id + "/logs")
    expect(status == 200 and b"job-fail" in data, "failed job log wrong: %r" % data)

    status, _, data = request(
        "/__jobs", "POST", {"Content-Type": "application/json"},
        json.dumps({"cmd": "exec sleep 30"}).encode(),
    )
    cancel_id = json.loads(data)["id"]
    expect(wait_for(lambda: json.loads(request("/__jobs/" + cancel_id)[2]).get("status") == "running", timeout=5.0),
           "cancelled job did not start")
    status, _, data = request("/__jobs/" + cancel_id + "/cancel", "POST", {"Content-Type": "application/json"}, b"")
    expect(status == 200 and json.loads(data)["status"] == "cancelled",
           "cancel job failed: %s %s" % (status, data))

    status, _, data = request("/__jobs", "POST", {"Content-Type": "application/json"}, b"{}")
    expect(status == 400, "job without cmd should be 400: %s %s" % (status, data))
    status, _, data = request("/__jobs/job-missing")
    expect(status == 404, "missing job should be 404: %s %s" % (status, data))


def wait_job_status(request, job_id, wanted, timeout=8.0):
    wanted = {wanted} if isinstance(wanted, str) else set(wanted)
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        status, _, data = request("/__jobs/" + job_id)
        if status == 200:
            detail = json.loads(data)
            if detail.get("status") in wanted:
                return detail
        time.sleep(0.05)
    raise AssertionError("job %s did not reach %s" % (job_id, sorted(wanted)))


def create_job_request(request, payload):
    status, _, data = request(
        "/__jobs", "POST", {"Content-Type": "application/json"},
        json.dumps(payload).encode(),
    )
    expect(status == 200, "create job failed: %s %s" % (status, data))
    return json.loads(data)["id"]


def phase_b3_transfer(tmp, request):
    """B3: streaming upload checksum and Range download through nginx."""
    payload = bytes((i % 251) for i in range(300 * 1024))
    digest = hashlib.sha256(payload).hexdigest()
    target = tmp / "b3-payload.bin"
    status, _, data = request(
        "/__upload?path=%s" % target, "POST",
        {"Content-Type": "application/octet-stream", "X-Upload-SHA256": digest},
        payload,
    )
    expect(status == 200, "B3 upload failed: %s %s" % (status, data))
    uploaded = json.loads(data)
    expect(uploaded["size"] == len(payload) and uploaded["sha256"] == digest,
           "upload checksum response wrong: %s" % uploaded)

    status, headers, data = request(
        "/__download?path=%s" % target, headers={"Range": "bytes=1000-1999"})
    expect(status == 206, "range download should be 206: %s" % status)
    expect(data == payload[1000:2000], "range download content mismatch")
    expect(header_value(headers, "Content-Range") == "bytes 1000-1999/%d" % len(payload),
           "Content-Range wrong: %s" % headers)

    status, headers, data = request(
        "/__download?path=%s" % target, headers={"Range": "bytes=300000-"})
    expect(status == 206 and data == payload[300000:] and
           header_value(headers, "Content-Range") == "bytes 300000-%d/%d" % (len(payload) - 1, len(payload)),
           "open-ended range wrong: %s %r" % (status, data[:20]))

    status, _, data = request(
        "/__download?path=%s" % target, headers={"Range": "bytes=999999-"})
    expect(status == 416, "invalid range should be 416: %s %s" % (status, data))

    bad_target = tmp / "b3-bad.bin"
    status, _, data = request(
        "/__upload?path=%s" % bad_target, "POST",
        {"Content-Type": "application/octet-stream", "X-Upload-SHA256": "0" * 64},
        b"checksum-wrong",
    )
    expect(status == 400 and "checksum mismatch" in data.decode(), "bad checksum should be 400: %s %s" % (status, data))
    expect(not bad_target.exists(), "checksum failure must not create target")
    leftovers = [p.name for p in tmp.iterdir() if p.name.startswith(".wbupload.")]
    expect(not leftovers, "temporary upload files left behind: %s" % leftovers)


def phase_b4_pack_artifacts(tmp, request):
    """B4: directory packing and job artifacts through nginx."""
    src = tmp / "pack-src"
    (src / "sub").mkdir(parents=True, exist_ok=True)
    (src / "a.txt").write_text("alpha", encoding="utf-8")
    (src / "sub" / "b.txt").write_text("beta", encoding="utf-8")
    output = tmp / "pack-out" / "pack.tar.gz"
    status, _, data = request(
        "/__pack", "POST", {"Content-Type": "application/json"},
        json.dumps({"path": str(src), "output": str(output)}).encode(),
    )
    expect(status == 200, "pack failed: %s %s" % (status, data))
    packed = json.loads(data)
    expect(output.exists() and packed["format"] == "tar.gz" and packed["size"] == output.stat().st_size,
           "pack result wrong: %s" % packed)
    expect(packed["sha256"] == hashlib.sha256(output.read_bytes()).hexdigest(),
           "pack checksum mismatch: %s" % packed)
    with tarfile.open(output, "r:gz") as tf:
        names = {member.name: tf.extractfile(member).read() for member in tf.getmembers() if member.isfile()}
    expect(names.get("pack-src/a.txt") == b"alpha" and names.get("pack-src/sub/b.txt") == b"beta",
           "packed archive contents wrong: %s" % names)
    status, _, data = request("/__download?path=%s" % output)
    expect(status == 200 and data == output.read_bytes(), "packed archive download failed")
    status, _, data = request(
        "/__pack", "POST", {"Content-Type": "application/json"},
        json.dumps({"path": str(src), "output": str(src / "inside.tar.gz")}).encode(),
    )
    expect(status == 400, "pack into source dir should be 400: %s %s" % (status, data))

    job_id = create_job_request(request, {
        "cmd": "mkdir -p artifact-dir && printf artifact-a > artifact-dir/a.txt "
               "&& printf artifact-b > artifact-dir/b.txt && printf artifact-log",
        "artifacts": ["artifact-dir"],
    })
    detail = wait_job_status(request, job_id, {"succeeded", "failed", "timed_out", "cancelled"})
    expect(detail["status"] == "succeeded", "artifact job failed: %s" % detail)
    arts = {item["name"]: item for item in detail["artifacts"]}
    expect(set(arts) == {"artifact-dir/a.txt", "artifact-dir/b.txt"},
           "unexpected artifacts: %s" % detail["artifacts"])
    expect(arts["artifact-dir/a.txt"]["size"] == len(b"artifact-a") and
           arts["artifact-dir/a.txt"]["sha256"] == hashlib.sha256(b"artifact-a").hexdigest(),
           "artifact metadata wrong: %s" % arts["artifact-dir/a.txt"])
    status, _, data = request("/__jobs/%s/artifacts" % job_id)
    listed = json.loads(data)
    expect(status == 200 and len(listed["artifacts"]) == 2, "artifact list wrong: %s %s" % (status, data))
    status, headers, data = request("/__jobs/%s/artifacts/artifact-dir/a.txt" % job_id)
    expect(status == 200 and data == b"artifact-a", "artifact download failed: %s %r" % (status, data))
    status, headers, data = request(
        "/__jobs/%s/artifacts/artifact-dir/a.txt" % job_id,
        headers={"Range": "bytes=0-7"},
    )
    expect(status == 206 and data == b"artifact", "artifact range failed: %s %r" % (status, data[:20]))
    status, _, data = request("/__jobs/%s/logs" % job_id)
    expect(status == 200 and data == b"artifact-log", "job logs changed by artifacts: %r" % data)

    failed_id = create_job_request(request, {
        "cmd": "tar -czf out.tar.gz missing-dir",
        "artifacts": ["out.tar.gz"],
    })
    failed = wait_job_status(request, failed_id, {"succeeded", "failed", "timed_out", "cancelled"})
    expect(failed["status"] == "failed" and failed["exit_code"] != 0,
           "failing pack job should be failed: %s" % failed)
    expect(not failed["artifacts"], "failed job must not collect partial artifacts: %s" % failed)
    missing_id = create_job_request(request, {
        "cmd": "printf ok",
        "artifacts": ["missing-artifact.bin"],
    })
    missing = wait_job_status(request, missing_id, {"succeeded", "failed", "timed_out", "cancelled"})
    expect(missing["status"] == "succeeded" and not missing["artifacts"] and missing.get("artifact_errors"),
           "missing declared artifact should be reported: %s" % missing)
    status, _, data = request(
        "/__jobs", "POST", {"Content-Type": "application/json"},
        json.dumps({"cmd": "true", "artifacts": [{"path": "x", "name": "bad/name"}]}).encode(),
    )
    expect(status == 400, "invalid artifact name should be 400: %s %s" % (status, data))


def phase_b5_protocol(env, request):
    """B5: cmd_gzip_base64 protocol, capability probe and legacy compatibility."""
    status, _, data = request("/__capabilities")
    caps = json.loads(data)
    expect(status == 200 and caps["protocol_version"] >= 2 and
           "cmd_gzip_base64" in caps["capabilities"],
           "capabilities wrong: %s %s" % (status, data))
    status, _, data = request("/healthz")
    health = json.loads(data)
    expect(health.get("protocol_version") == 2 and "cmd_gzip_base64" in health.get("capabilities", []),
           "healthz missing protocol capabilities: %s" % data)

    command = "printf '你好-B5-%s' ok"
    encoded = base64.b64encode(gzip.compress(command.encode("utf-8"))).decode("ascii")
    status, _, data = request(
        "/__exec", "POST", {"Content-Type": "application/json"},
        json.dumps({"cmd_gzip_base64": encoded}).encode(),
    )
    expect(status == 200 and json.loads(data)["stdout"] == "你好-B5-ok",
           "compressed exec failed: %s %s" % (status, data))
    status, _, data = request(
        "/__exec", "POST", {"Content-Type": "application/json"},
        json.dumps({"cmd": "printf legacy-ok"}).encode(),
    )
    expect(status == 200 and json.loads(data)["stdout"] == "legacy-ok",
           "legacy cmd exec failed: %s %s" % (status, data))
    status, _, data = request(
        "/__exec", "POST", {"Content-Type": "application/json"},
        json.dumps({"cmd_gzip_base64": "not-valid-base64!!"}).encode(),
    )
    expect(status == 400 and b"cmd_gzip_base64" in data,
           "bad compressed field should be 400 with clear error: %s %s" % (status, data))
    status, _, data = request(
        "/__exec", "POST", {"Content-Type": "application/json"},
        json.dumps({"cmd_gzip_base64": base64.b64encode(b"not-gzip").decode("ascii")}).encode(),
    )
    expect(status == 400, "non-gzip payload should be 400: %s %s" % (status, data))

    result = subprocess.run(
        [sys.executable, str(REPO / "client" / "wbexec.py"),
         "--url", "http://127.0.0.1:%d" % PUBLIC_PORT, "--", command],
        env=env, text=True, encoding="utf-8",
        stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=30,
    )
    expect(result.returncode == 0 and result.stdout == "你好-B5-ok",
           "client compressed exec failed: rc=%s out=%r err=%r" %
           (result.returncode, result.stdout, result.stderr))


def phase_d1_export(tmp, request):
    """D1: explicit directory export with manifest, checksums and tar.zst."""
    src = tmp / "export-src"
    proj = src / "proj"
    etc = src / "etc"
    (proj / "sub").mkdir(parents=True, exist_ok=True)
    etc.mkdir(parents=True, exist_ok=True)
    (proj / "a.txt").write_text("alpha", encoding="utf-8")
    (proj / "sub" / "b.txt").write_text("beta", encoding="utf-8")
    (etc / "app.conf").write_text("key=value\n", encoding="utf-8")
    out_dir = tmp / "export-out"
    out_dir.mkdir()
    output = out_dir / "proj-etc.tar.gz"
    status, _, data = request(
        "/__export", "POST", {"Content-Type": "application/json"},
        json.dumps({
            "paths": [str(proj), str(etc)],
            "format": "tar.gz",
            "output": str(output),
        }).encode(),
    )
    expect(status == 200, "export failed: %s %s" % (status, data))
    result = json.loads(data)
    expect(output.exists() and result["format"] == "tar.gz" and
           result["size"] == output.stat().st_size,
           "export result wrong: %s" % result)
    expect(result["sha256"] == hashlib.sha256(output.read_bytes()).hexdigest(),
           "export archive checksum mismatch: %s" % result)
    expect(result["files"] == 3 and result["directories"] == 3,
           "export summary wrong: %s" % result)
    manifest_path = Path(result["manifest_path"])
    checksums_path = Path(result["checksums_path"])
    expect(manifest_path.exists() and checksums_path.exists(), "export sidecars missing")
    expect(checksums_path.read_text(encoding="utf-8").strip() ==
           "%s  %s" % (result["sha256"], output.name),
           "export checksum sidecar wrong")
    manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    expect(manifest.get("schema") == 1 and
           manifest.get("archive", {}).get("sha256") == result["sha256"],
           "export sidecar manifest wrong: %s" % manifest)
    with tarfile.open(output, "r:gz") as tf:
        names = {
            member.name: tf.extractfile(member).read()
            for member in tf.getmembers() if member.isfile()
        }
    expect(set(names) == {
        "proj/a.txt", "proj/sub/b.txt", "etc/app.conf",
        ".wb-export/manifest.json", ".wb-export/SHA256SUMS",
    }, "export archive contents wrong: %s" % sorted(names))
    embedded = json.loads(names[".wb-export/manifest.json"])
    expect(embedded.get("schema") == 1 and "archive" not in embedded,
           "embedded manifest wrong: %s" % embedded)
    sums = names[".wb-export/SHA256SUMS"].decode("utf-8")
    for entry in embedded["entries"]:
        if entry["type"] != "file":
            continue
        file_bytes = names[entry["path"]]
        expect(entry["sha256"] == hashlib.sha256(file_bytes).hexdigest(),
               "manifest checksum wrong for %s" % entry["path"])
        expect("%s  %s" % (entry["sha256"], entry["path"]) in sums,
               "SHA256SUMS missing %s" % entry["path"])

    # Archive download and local extraction must work.
    status, _, archive_bytes = request("/__download?path=%s" % output)
    expect(status == 200 and archive_bytes == output.read_bytes(), "export download failed")
    local = tmp / "export-local"
    local.mkdir()
    local_archive = local / output.name
    local_archive.write_bytes(archive_bytes)
    with tarfile.open(local_archive, "r:gz") as tf:
        tf.extractall(local / "unpacked")
    expect((local / "unpacked" / "proj" / "a.txt").read_bytes() == b"alpha",
           "export unpack failed")

    if shutil.which("zstd"):
        zst = out_dir / "proj.tar.zst"
        status, _, data = request(
            "/__export", "POST", {"Content-Type": "application/json"},
            json.dumps({"paths": [str(proj)], "format": "tar.zst", "output": str(zst)}).encode(),
        )
        expect(status == 200, "zstd export failed: %s %s" % (status, data))
        raw = zst.read_bytes()
        expect(len(raw) >= 4 and raw[:4] == b"\x28\xb5\x2f\xfd", "zstd magic wrong")
        tar_bytes = subprocess.run(
            ["zstd", "-dc", str(zst)], check=True, stdout=subprocess.PIPE,
        ).stdout
        with tarfile.open(fileobj=io.BytesIO(tar_bytes), mode="r:") as tf:
            znames = {member.name for member in tf.getmembers() if member.isfile()}
        expect({"proj/a.txt", "proj/sub/b.txt", ".wb-export/manifest.json"} <= znames,
               "zstd archive contents wrong: %s" % sorted(znames))
    else:
        print("SKIP: zstd not available; tar.zst export not exercised")

    status, _, data = request(
        "/__export", "POST", {"Content-Type": "application/json"},
        json.dumps({"paths": []}).encode(),
    )
    expect(status == 400, "empty export paths should be 400: %s %s" % (status, data))
    status, _, data = request(
        "/__export", "POST", {"Content-Type": "application/json"},
        json.dumps({"paths": [str(proj)], "output": str(proj / "inside.tar.gz")}).encode(),
    )
    expect(status == 400, "export inside source should be 400: %s %s" % (status, data))
    status, _, data = request(
        "/__export", "POST", {"Content-Type": "application/json"},
        json.dumps({"paths": [str(src / "missing")]}).encode(),
    )
    expect(status == 404, "missing export source should be 404: %s %s" % (status, data))


def phase_d2_sync(tmp, request):
    """D2: project sync with rsync, safe pull swap, delete/dry-run and summary."""
    if not shutil.which("rsync"):
        print("SKIP: rsync not available; D2 project sync not exercised")
        return
    proj = tmp / "sync-proj"
    remote = tmp / "sync-remote"
    (proj / "sub").mkdir(parents=True, exist_ok=True)
    remote.mkdir(parents=True, exist_ok=True)
    (proj / "a.txt").write_text("alpha", encoding="utf-8")
    (proj / "sub" / "b.txt").write_text("beta", encoding="utf-8")
    (proj / "local.txt").write_text("local-only", encoding="utf-8")
    (remote / "remote.txt").write_text("remote-only", encoding="utf-8")

    status, _, data = request(
        "/__sync", "POST", {"Content-Type": "application/json"},
        json.dumps({"path": str(proj), "remote": str(remote), "direction": "push"}).encode(),
    )
    expect(status == 200, "sync push failed: %s %s" % (status, data))
    result = json.loads(data)
    expect(result["ok"] and result["tool"] == "rsync" and result["direction"] == "push" and
           result["summary"].get("transferred_files") == 3,
           "sync push result wrong: %s" % result)
    expect((remote / "a.txt").read_text(encoding="utf-8") == "alpha" and
           (remote / "sub" / "b.txt").read_text(encoding="utf-8") == "beta",
           "sync push did not copy files")

    (remote / "a.txt").write_text("alpha-remote", encoding="utf-8")
    (remote / "new.txt").write_text("new", encoding="utf-8")
    (remote / "local.txt").unlink()
    status, _, data = request(
        "/__sync", "POST", {"Content-Type": "application/json"},
        json.dumps({"path": str(proj), "remote": str(remote), "direction": "pull"}).encode(),
    )
    expect(status == 200, "sync pull failed: %s %s" % (status, data))
    expect((proj / "a.txt").read_text(encoding="utf-8") == "alpha-remote" and
           (proj / "new.txt").read_text(encoding="utf-8") == "new" and
           (proj / "local.txt").read_text(encoding="utf-8") == "local-only" and
           (proj / "remote.txt").read_text(encoding="utf-8") == "remote-only",
           "sync pull merge wrong")

    (remote / "remote.txt").unlink()
    status, _, data = request(
        "/__sync", "POST", {"Content-Type": "application/json"},
        json.dumps({"path": str(proj), "remote": str(remote), "direction": "pull", "delete": True}).encode(),
    )
    expect(status == 200, "sync pull delete failed: %s %s" % (status, data))
    expect(not (proj / "local.txt").exists() and not (proj / "remote.txt").exists(),
           "sync pull delete should remove local-only files")

    (remote / "dry.txt").write_text("dry", encoding="utf-8")
    status, _, data = request(
        "/__sync", "POST", {"Content-Type": "application/json"},
        json.dumps({"path": str(proj), "remote": str(remote), "direction": "pull",
                    "dry_run": True, "exclude": ["*.log"]}).encode(),
    )
    expect(status == 200, "sync dry-run failed: %s %s" % (status, data))
    expect(not (proj / "dry.txt").exists(), "sync dry-run must not modify the project")
    expect("dry.txt" in json.loads(data).get("output", ""), "sync dry-run output missing plan")

    status, _, data = request(
        "/__sync", "POST", {"Content-Type": "application/json"},
        json.dumps({"path": str(proj), "remote": str(tmp / "missing-remote"), "direction": "pull"}).encode(),
    )
    expect(status == 404 and (proj / "a.txt").exists(),
           "missing sync remote should be 404 and keep project: %s %s" % (status, data))
    status, _, data = request(
        "/__sync", "POST", {"Content-Type": "application/json"},
        json.dumps({"path": str(proj), "remote": ""}).encode(),
    )
    expect(status == 400, "empty sync remote should be 400: %s %s" % (status, data))
    expect(not list(tmp.glob(".wbsync-*")), "sync left temporary staging directories behind")

    status, _, data = request("/__capabilities")
    caps = json.loads(data)
    expect(status == 200 and "project_sync" in caps.get("capabilities", []),
           "project_sync capability missing: %s %s" % (status, data))


def phase_a_checks(tmp, routes, stack, request):
    """Phase A: config versions, reload, route lint, log rotation and diagnostics."""
    state = tmp / "state"
    extra = routes / "extra.conf"
    route_v1 = 'location /extra/ {\n    default_type text/plain;\n    return 200 "extra-v1";\n}\n'
    route_v2 = 'location /extra/ {\n    default_type text/plain;\n    return 200 "extra-v2";\n}\n'

    # A1: a new route snippet becomes active after reload
    extra.write_text(route_v1, encoding="utf-8")
    pid_before = int((state / "nginx.pid").read_text().strip())
    result = stack("reload")
    expect("config" in result.stdout and (state / "nginx.conf").as_posix() in result.stdout,
           "reload output must name the config file: %s" % result.stdout)
    status, _, data = request("/extra/x")
    expect(status == 200 and data == b"extra-v1", "reload did not apply the new route: %s %r" % (status, data))
    pid_after = int((state / "nginx.pid").read_text().strip())
    expect(pid_before == pid_after, "reload must keep the nginx master pid (%s != %s)" % (pid_before, pid_after))

    # A2: status.json and the X-WB-Config header report the same effective version
    status_json = json.loads((state / "status.json").read_text(encoding="utf-8"))
    expect(status_json["config_hash"][:12] in result.stdout, "reload should print the config version")
    status, headers, _ = request("/sw.js")
    expect(status == 200 and header_value(headers, "X-WB-Config") == status_json["config_hash"],
           "X-WB-Config header must match status.json: %s" % headers)
    status, headers, _ = request("/healthz")
    expect(header_value(headers, "X-WB-Config") == status_json["config_hash"],
           "healthz must carry the config version header")
    health = json.loads(stack("health").stdout)
    expect(health["ok"] is True, "health should be ok: %s" % health)
    cfg_state = health["config"]
    expect(cfg_state["hash_effective"] == cfg_state["hash_sources"] == cfg_state["hash_disk"],
           "config versions should converge after reload: %s" % cfg_state)
    expect(cfg_state["pending_reload"] is False, "pending_reload should be false after reload")
    expect(cfg_state["rendered_at"] and cfg_state["applied_at"], "status must record render/apply times")
    expect(health["logs"]["total_bytes"] > 0 and health["logs"]["limit_bytes"] > 0,
           "health must report log sizes")
    expect(health["disk"]["filesystems"] and health["disk"]["ok"] is True, "health must report disk space")

    # A2: editing sources without reload leaves rendered and effective versions apart
    extra.write_text(route_v2, encoding="utf-8")
    status, _, data = request("/extra/x")
    expect(data == b"extra-v1", "unreloaded change must not be active yet")
    health = json.loads(stack("health").stdout)
    expect(health["config"]["pending_reload"] is True, "health must show a pending reload: %s" % health["config"])
    expect(health["config"]["hash_sources"] != health["config"]["hash_effective"],
           "pending config should have a different source hash")
    status_result = stack("status")
    expect(status_result.returncode == 0 and "PENDING" in status_result.stdout,
           "status must show PENDING: %s" % status_result.stdout)

    # A1: start also applies a changed config to a running nginx
    stack("start")
    status, _, data = request("/extra/x")
    expect(status == 200 and data == b"extra-v2", "start must hot-reload changed config: %r" % data)

    # A5: lint rejects duplicate locations before nginx sees them
    dup1, dup2 = routes / "dup1.conf", routes / "dup2.conf"
    dup1.write_text("location /dupe/ { return 200 a; }\n", encoding="utf-8")
    dup2.write_text("location /dupe/ { return 200 b; }\n", encoding="utf-8")
    result = stack("reload", check=False)
    expect(result.returncode != 0, "duplicate locations must be rejected")
    expect("duplicate location" in result.stdout and "dup1.conf" in result.stdout and "dup2.conf" in result.stdout,
           "lint error must name both files: %s" % result.stdout)
    dup1.unlink()
    dup2.unlink()
    status, _, data = request("/extra/x")
    expect(data == b"extra-v2", "a rejected lint result must not affect the running nginx")

    # A1: nginx -t failure aborts reload and keeps the old config active
    extra.write_text(route_v2 + "not_a_real_directive foo;\n", encoding="utf-8")
    result = stack("reload", check=False)
    expect(result.returncode != 0, "invalid nginx config must fail reload")
    expect("extra.conf" in result.stdout,
           "nginx -t error must point at the source route file: %s" % result.stdout)
    status, _, data = request("/extra/x")
    expect(status == 200 and data == b"extra-v2", "old config must stay active after failed reload")
    status, _, data = request("/healthz")
    expect(status == 200, "public healthz must still answer after failed reload")
    health = json.loads(stack("health").stdout)
    expect(health["config"]["pending_reload"] is True, "failed reload must leave the new config pending")
    expect(int((state / "nginx.pid").read_text().strip()) == pid_before, "failed reload must not restart nginx")
    extra.write_text(route_v2, encoding="utf-8")
    stack("reload")
    status, _, data = request("/extra/x")
    expect(data == b"extra-v2", "reload should apply the fixed config")

    # A3: size-based rotation, reopen via SIGUSR1, bounded history
    for _ in range(25):
        request("/__exec", "POST", {"Content-Type": "application/json"},
                json.dumps({"cmd": "true"}).encode())
        request("/healthz")
    result = stack("rotate-logs")
    expect("nginx-access" in result.stdout and "wbexec" in result.stdout,
           "expected nginx-access and wbexec logs to rotate: %s" % result.stdout)
    expect((state / "nginx-access.log.1").exists() and (state / "wbexec.log.1").exists(),
           "rotated history files missing")
    time.sleep(0.2)  # let services process SIGUSR1
    wbexec_rotated_size = (state / "wbexec.log.1").stat().st_size
    request("/__exec", "POST", {"Content-Type": "application/json"},
            json.dumps({"cmd": "true"}).encode())
    expect(wait_for(lambda: (state / "wbexec.log").exists() and (state / "wbexec.log").stat().st_size > 0),
           "wbexec must reopen the fresh log file on SIGUSR1")
    expect((state / "wbexec.log.1").stat().st_size == wbexec_rotated_size,
           "wbexec must write to the fresh log after rotation, not the rotated file")
    marker = "/__rotate-marker-%d" % time.time_ns()
    status, _, _ = request(marker)
    expect(wait_for(lambda: marker in (state / "nginx-access.log").read_text(encoding="utf-8", errors="replace")),
           "nginx must reopen its access log on SIGUSR1")
    expect(marker not in (state / "nginx-access.log.1").read_text(encoding="utf-8", errors="replace"),
           "rotated nginx log must stay frozen")
    for _ in range(5):
        stack("rotate-logs", "--force")
    history = sorted(item.name for item in state.iterdir()
                     if item.name.startswith("wbexec.log") and item.name != "wbexec.log")
    expect(set(history) <= {"wbexec.log.1", "wbexec.log.2"} and "wbexec.log.2" in history,
           "log history must stay bounded by WB_LOG_KEEP: %s" % history)
    result = stack("logs", "nginx", "--lines", "3")
    expect(result.returncode == 0 and "nginx-error.log" in result.stdout,
           "logs nginx should read nginx-error.log")

    # A4: diagnostics are structured and isolated
    result = stack("diagnostics")
    expect(result.returncode == 0, "diagnostics failed: %s" % result.stdout)
    report = json.loads(result.stdout)
    for name in ("cpu", "memory", "disk", "inodes", "ports", "processes", "services",
                 "dns", "http", "https", "easytier"):
        expect(name in report["checks"], "diagnostics missing check %s" % name)
        expect(report["checks"][name]["status"] in ("ok", "fail", "skipped"),
               "unexpected status for %s: %s" % (name, report["checks"][name]))
    expect(report["checks"]["cpu"]["status"] == "ok" and report["checks"]["cpu"]["cores"] >= 1,
           "cpu diagnostics failed: %s" % report["checks"]["cpu"])
    expect(report["checks"]["memory"]["status"] == "ok" and report["checks"]["memory"]["total_bytes"] > 0,
           "memory diagnostics failed: %s" % report["checks"]["memory"])
    expect(report["checks"]["disk"]["status"] == "ok", "disk diagnostics failed: %s" % report["checks"]["disk"])
    for name in ("nginx", "wbexec", "edge"):
        expect(report["checks"]["processes"][name]["running"] is True,
               "diagnostics must see %s running" % name)
    upstreams = report["checks"]["services"]["upstreams"]
    expect(any(item["upstream"] == "127.0.0.1:39080" and item.get("tcp") == "ok" for item in upstreams),
           "mock app upstream must be probed ok: %s" % upstreams)
    listening = [item["local"] for item in report["checks"]["ports"]["listening"]]
    expect(any(item.endswith(":%d" % PUBLIC_PORT) for item in listening),
           "public port missing from listening sockets: %s" % listening)
    local_report = json.loads(stack("diagnostics", "--no-network").stdout)
    expect("dns" not in local_report["checks"], "--no-network should skip network probes")

    # A1: reload falls back to start when nginx is not running
    stack("stop")
    result = stack("reload")
    expect("starting the stack instead" in result.stdout,
           "reload without nginx should fall back to start: %s" % result.stdout)
    status, _, _ = request("/healthz")
    expect(status == 200, "reload fallback did not start the stack")


def phase_c1_services(tmp, stack, request):
    """C1: service manifest generates routes/index and reloads with manual routes."""
    state = tmp / "state"
    manifest = tmp / "services.json"
    routes = tmp / "routes.d"
    services = [{
        "name": "svc",
        "title": "Mock Service",
        "public_paths": ["/svc/", "/svc2/"],
        "upstream": "127.0.0.1:%d" % APP_PORT,
        "websocket": True,
        "health": {"type": "http", "url": "http://127.0.0.1:%d/healthz" % APP_PORT},
        "auth": {"hook": "/_internal/login"},
        "route": {"mode": "generated"},
    }, {
        "name": "manual",
        "title": "Manual Route",
        "public_paths": ["/manual/"],
        "upstream": "127.0.0.1:%d" % APP_PORT,
        "route": {"mode": "manual"},
    }]
    manifest.write_text(json.dumps({"schema": 2, "services": services}, indent=2), encoding="utf-8")

    result = stack("reload")
    expect("reloaded nginx" in result.stdout and "config" in result.stdout,
           "manifest service reload failed: %s" % result.stdout)
    expect((state / "rendered-services.d" / "svc.conf").exists(),
           "generated service route missing")
    expect(not (state / "rendered-services.d" / "manual.conf").exists(),
           "manual service entry must not generate a route")
    generated = (state / "rendered-services.d" / "svc.conf").read_text(encoding="utf-8")
    expect("location /svc/ {" in generated and "location /svc2/ {" in generated
           and "auth_request /_internal/login;" in generated
           and "proxy_pass http://127.0.0.1:%d;" % APP_PORT in generated
           and "proxy_set_header Upgrade $http_upgrade;" in generated,
           "generated service route content wrong: %s" % generated)
    # The hook location is handwritten in routes.d, so it must not be regenerated.
    expect(not (state / "rendered-services.d" / "_hooks.conf").exists(),
           "handwritten hook location must not be generated again")
    expect("include %s/*.conf;" % (state / "rendered-services.d") in
           (state / "nginx.conf").read_text(encoding="utf-8"),
           "nginx.conf must include rendered-services.d")

    index = json.loads((state / "services-index.json").read_text(encoding="utf-8"))
    status_json = json.loads((state / "status.json").read_text(encoding="utf-8"))
    expect(index["schema"] == 2 and index["config_hash"] == status_json["config_hash"]
           and index["source"] == str(manifest)
           and len(index["services"]) == 2,
           "services-index.json wrong: %s" % index)
    entry = index["services"][0]
    expect(entry["name"] == "svc" and entry["title"] == "Mock Service"
           and entry["public_paths"] == ["/svc/", "/svc2/"]
           and entry["websocket"] is True
           and entry["route_mode"] == "generated"
           and entry["generated_route"] == "rendered-services.d/svc.conf"
           and "route" not in entry
           and entry["auth"] == {"hook": "/_internal/login"},
           "service entry wrong: %s" % entry)
    manual_entry = index["services"][1]
    expect(manual_entry["name"] == "manual" and manual_entry["route_mode"] == "manual"
           and manual_entry["generated_route"] is None
           and manual_entry["public_paths"] == ["/manual/"],
           "manual service entry wrong: %s" % manual_entry)

    cookie_name = "app-auth-" + base64.urlsafe_b64encode(
        hashlib.sha256(SANDBOX_HOST.encode("utf-8")).digest()
    ).decode("ascii").rstrip("=")
    status, _, _ = request("/svc/")
    expect(status == 401, "service auth hook should reject without cookie: %s" % status)
    status, _, data = request("/svc/hello?x=1", headers={
        "Cookie": "%s=abc" % cookie_name,
        "Upgrade": "websocket",
        "Connection": "Upgrade",
    })
    payload = json.loads(data)
    expect(status == 200 and payload["path"] == "/svc/hello?x=1",
           "manifest service proxy path wrong: %s %s" % (status, payload))
    expect(payload["headers"].get("upgrade") == "websocket"
           and payload["headers"].get("connection", "").lower() == "upgrade",
           "manifest websocket headers missing: %s" % payload["headers"])
    status, _, data = request("/api/models")
    expect(status == 200 and json.loads(data)["service"] == "app",
           "handwritten routes must keep working beside the manifest")

    # Manifest errors are reported at render time and leave the running config active.
    duplicate = services + [{
        "name": "other", "public_paths": ["/svc/"], "upstream": "127.0.0.1:%d" % APP_PORT,
        "route": {"mode": "generated"},
    }]
    manifest.write_text(json.dumps({"schema": 2, "services": duplicate}, indent=2), encoding="utf-8")
    result = stack("reload", check=False)
    expect(result.returncode != 0 and "duplicate public path" in result.stdout
           and "svc" in result.stdout and "other" in result.stdout
           and str(manifest) in result.stdout,
           "duplicate manifest path must fail reload with clear error: %s" % result.stdout)
    status, _, data = request("/svc/hello", headers={"Cookie": "%s=abc" % cookie_name})
    expect(status == 200 and json.loads(data)["path"] == "/svc/hello",
           "running service must survive rejected manifest")
    manifest.write_text(json.dumps({"schema": 2, "services": services}, indent=2), encoding="utf-8")


def phase_c2_workbench(tmp, stack, request):
    """C2: static workbench page and loopback JSON API through nginx."""
    state = tmp / "state"
    status_json = json.loads((state / "status.json").read_text(encoding="utf-8"))

    status, headers, _ = request("/workbench")
    expect(status == 302 and header_value(headers, "Location") == "/workbench/",
           "workbench slash redirect wrong: %s %s" % (status, headers))

    status, headers, data = request("/workbench/")
    expect(status == 200 and "text/html" in (header_value(headers, "Content-Type") or "").lower(),
           "workbench page not served as html: %s %s" % (status, headers))
    expect(header_value(headers, "X-WB-Config") == status_json["config_hash"],
           "workbench page must carry the config version header")
    html = data.decode("utf-8")
    for marker in ("服务入口", "当前状态", "异步任务", "任务日志", "文件上传与下载", "资源与网络诊断"):
        expect(marker in html, "workbench page missing section %s" % marker)
    expect("https://" not in html, "workbench page must not depend on external assets")

    status, headers, data = request("/workbench/app.js")
    expect(status == 200 and "javascript" in (header_value(headers, "Content-Type") or "").lower()
           and b"/__jobs" in data and b"/workbench/api/diagnostics" in data,
           "workbench script missing or not served: %s" % status)
    status, headers, data = request("/workbench/style.css")
    expect(status == 200 and "text/css" in (header_value(headers, "Content-Type") or "").lower()
           and b"--accent" in data,
           "workbench stylesheet missing or not served: %s" % status)

    status, _, data = request("/workbench/api/services")
    payload = json.loads(data)
    expect(status == 200 and payload["ok"] is True
           and payload["config_hash"] == status_json["config_hash"]
           and any(item["name"] == "svc" for item in payload["services"]),
           "workbench services API wrong: %s %s" % (status, payload))

    status, _, data = request("/workbench/api/health")
    health = json.loads(data)
    expect(status == 200 and health["ok"] is True
           and health["services"]["workbench"]["running"] is True
           and health["services"]["workbench"]["health"] == "ok"
           and health["config"]["hash_effective"] == status_json["config_hash"],
           "workbench health API wrong: %s %s" % (status, health))
    status, _, data = request("/workbench/api/config")
    config = json.loads(data)
    expect(status == 200 and config["ok"] is True
           and config["hash_effective"] == status_json["config_hash"],
           "workbench config API wrong: %s %s" % (status, config))

    status, _, data = request("/workbench/api/diagnostics?network=0&timeout=0.5")
    report = json.loads(data)
    expect(status == 200 and "dns" not in report["checks"]
           and report["checks"]["processes"]["workbench"]["running"] is True
           and report["checks"]["cpu"]["status"] in ("ok", "fail", "skipped"),
           "workbench diagnostics API wrong: %s %s" % (status, report.get("checks")))

    status, _, data = request("/workbench/api/diagnostics?timeout=bad")
    expect(status == 400 and json.loads(data)["ok"] is False and b"timeout" in data,
           "workbench diagnostics must reject bad timeout: %s %s" % (status, data))
    status, _, data = request("/workbench/api/unknown")
    expect(status == 404 and json.loads(data)["ok"] is False,
           "workbench unknown API path should return JSON 404: %s %s" % (status, data))

    # The workbench process is managed like the other stack services.
    statuses = stack("status").stdout
    expect("workbench" in statuses and "health=ok" in statuses,
           "workbench missing from wbstack status: %s" % statuses)
    # Key workbench operations reuse the existing control-plane endpoints.
    job_id = json.loads(request(
        "/__jobs", "POST", {"Content-Type": "application/json"},
        json.dumps({"cmd": "printf c2-job"}).encode(),
    )[2])["id"]
    expect(wait_for(lambda: json.loads(request("/__jobs/" + job_id)[2]).get("status") == "succeeded"),
           "job created from workbench flow did not succeed")
    status, _, data = request("/__jobs/%s/logs" % job_id)
    expect(status == 200 and data == b"c2-job", "workbench job log wrong: %r" % data)
    target = tmp / "c2-upload.txt"
    status, _, data = request(
        "/__upload?path=%s" % target, "POST",
        {"Content-Type": "application/octet-stream"}, b"c2-upload",
    )
    expect(status == 200 and target.read_bytes() == b"c2-upload", "workbench upload flow failed")
    status, _, data = request("/__download?path=%s" % target)
    expect(status == 200 and data == b"c2-upload", "workbench download flow failed")


def main():
    if not shutil.which("nginx"):
        print("SKIP: nginx not installed", file=sys.stderr)
        return 77
    for name in ("wbexec", "edge-helper"):
        if not (REPO / "connect" / "bin" / name).exists():
            print("SKIP: missing Go binary %s (run bash scripts/build-go.sh)" % name, file=sys.stderr)
            return 77
    tmp = Path(tempfile.mkdtemp(prefix="wbconnect-smoke-"))
    app_srv = ThreadingHTTPServer(("127.0.0.1", APP_PORT), MockHandler)
    threading.Thread(target=app_srv.serve_forever, daemon=True).start()
    env = {k: v for k, v in os.environ.items() if not k.startswith(("WB_", "EDGE_"))}

    routes = tmp / "routes.d"
    routes.mkdir()
    (routes / "app.conf").write_text("""
location = /_internal/login {
    internal;
    proxy_pass http://edge_helper_upstream/_internal/login;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_pass_request_body off;
    proxy_set_header Content-Length "";
    proxy_set_header Host $host;
    proxy_set_header X-Original-URI $request_uri;
}
location = /_internal/key {
    internal;
    proxy_pass http://edge_helper_upstream/_internal/key;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_pass_request_body off;
    proxy_set_header Content-Length "";
    proxy_set_header Host $host;
}
location = /app {
    return 302 /app/;
}
location @app_login {
    add_header Cache-Control "no-store" always;
    return 302 $app_login_location;
}
location /app/ {
    auth_request /_internal/login;
    auth_request_set $app_login_location $upstream_http_x_login_location;
    error_page 401 = @app_login;
    proxy_pass http://127.0.0.1:39080/;
    proxy_http_version 1.1;
    proxy_set_header Host test.example;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $connection_upgrade;
}
location = /api {
    auth_request /_internal/key;
    auth_request_set $app_key $upstream_http_x_app_key;
    proxy_pass http://127.0.0.1:39080;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_set_header Host test.example;
    proxy_set_header Authorization "Bearer $app_key";
}
location /api/ {
    auth_request /_internal/key;
    auth_request_set $app_key $upstream_http_x_app_key;
    proxy_pass http://127.0.0.1:39080;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_set_header Host test.example;
    proxy_set_header Authorization "Bearer $app_key";
}
""", encoding="utf-8")

    token_file = tmp / "web.token"
    token_file.write_text("tok-123\n", encoding="utf-8")
    source_file = tmp / "config.json"
    source_file.write_text(json.dumps({"api_key": "secret-key"}), encoding="utf-8")
    hooks_file = tmp / "hooks.json"
    hooks_file.write_text(json.dumps({
        "hooks": {
            "/_internal/login": {
                "type": "cookie-login",
                "token_file": str(token_file),
                "cookie_host": SANDBOX_HOST,
                "cookie_prefix": "app-auth-",
                "login_path": "/app/",
            },
            "/_internal/key": {
                "type": "json-header",
                "source_file": str(source_file),
                "json_field": "api_key",
                "override_env": "APP_API_KEY",
                "header": "X-App-Key",
            },
        }
    }), encoding="utf-8")

    cfg = tmp / "wb.env"
    manifest = tmp / "services.json"
    manifest.write_text(json.dumps({"schema": 2, "services": []}), encoding="utf-8")
    cfg.write_text(
        "\n".join([
            "WB_BIND=127.0.0.1",
            "WB_PORT=%d" % PUBLIC_PORT,
            "WB_CONTROL_BIND=127.0.0.1",
            "WB_CONTROL_PORT=%d" % WBEXEC_PORT,
            "WB_WORKBENCH_BIND=127.0.0.1",
            "WB_WORKBENCH_PORT=%d" % WORKBENCH_PORT,
            "EDGE_BIND=127.0.0.1",
            "EDGE_PORT=%d" % EDGE_PORT,
            "EDGE_HOOKS_FILE=%s" % hooks_file,
            "ROUTES_DIR=%s" % routes,
            "SERVICES_FILE=%s" % manifest,
            "SANDBOX_HOST=%s" % SANDBOX_HOST,
            "PUBLIC_SCHEME=https",
            "WB_STATE_DIR=%s" % (tmp / "state"),
            "WB_WORKDIR=%s" % tmp,
            "WB_LOG_MAX_BYTES=2048",
            "WB_LOG_KEEP=2",
        ]) + "\n",
        encoding="utf-8",
    )

    def stack(*args, check=True):
        result = subprocess.run(
            [sys.executable, str(REPO / "bin" / "wbstack"), "--config", str(cfg), *args],
            env=env, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
        )
        if check and result.returncode != 0:
            print(result.stdout)
        return result

    try:
        stack("start")

        # health + control plane through nginx
        status, _, data = request("/healthz")
        expect(status == 200 and json.loads(data)["ok"] is True, "healthz failed")
        status, _, data = request("/")
        expect(status == 200 and json.loads(data)["service"] == "workbuddy-exec", "root status failed")
        status, _, data = request("/__exec", "POST",
                                  {"Content-Type": "application/json"},
                                  json.dumps({"cmd": "printf smoke-ok"}).encode())
        payload = json.loads(data)
        expect(payload["ok"] and payload["stdout"] == "smoke-ok", "exec failed: %s" % payload)
        up = tmp / "uploaded.txt"
        status, _, data = request("/__upload?path=%s" % up, "POST",
                                  {"Content-Type": "application/octet-stream"}, b"hello-upload")
        expect(status == 200 and json.loads(data)["size"] == 12, "upload failed")
        expect(up.read_bytes() == b"hello-upload", "upload content mismatch")
        status, _, data = request("/__download?path=%s" % up)
        expect(status == 200 and data == b"hello-upload", "download failed")

        # root Scope Service Worker neutraliser
        status, headers, data = request("/sw.js")
        expect(status == 200 and b"unregister" in data, "sw.js neutraliser failed")

        # cookie-login flow + websocket headers
        status, headers, _ = request("/app")
        expect(status == 302 and headers.get("Location") == "/app/", "app slash redirect failed")
        status, headers, _ = request("/app/")
        expect(status == 302, "app should redirect without cookie")
        expect(headers.get("Location") == "/app/?token=tok-123", "login location wrong: %s" % headers.get("Location"))
        status, _, data = request("/app/?token=tok-123")
        payload = json.loads(data)
        expect(status == 200 and payload["path"] == "/?token=tok-123", "app proxy path wrong")
        expect(payload["headers"].get("host") == SANDBOX_HOST, "Host not rewritten")

        cookie_name = "app-auth-" + base64.urlsafe_b64encode(
            hashlib.sha256(SANDBOX_HOST.encode("utf-8")).digest()
        ).decode("ascii").rstrip("=")
        status, _, data = request("/app/assets/app.js?x=1", headers={"Cookie": "%s=abc" % cookie_name})
        payload = json.loads(data)
        expect(status == 200 and payload["path"] == "/assets/app.js?x=1", "prefix strip failed")
        status, _, data = request("/app/ws", headers={
            "Cookie": "%s=abc" % cookie_name,
            "Upgrade": "websocket",
            "Connection": "Upgrade",
        })
        payload = json.loads(data)
        expect(payload["headers"].get("upgrade") == "websocket", "ws Upgrade not forwarded")
        expect(payload["headers"].get("connection", "").lower() == "upgrade", "ws Connection not forwarded")

        time.sleep(0.02)
        token_file.write_text("tok-456\n", encoding="utf-8")
        status, headers, _ = request("/app/")
        expect(status == 302 and headers.get("Location") == "/app/?token=tok-456", "token rotation not picked up")

        # json-header injection and rotation
        status, _, data = request("/api/models", headers={"Authorization": "Bearer client-wrong"})
        payload = json.loads(data)
        expect(status == 200 and payload["service"] == "app", "api proxy failed")
        expect(payload["headers"].get("authorization") == "Bearer secret-key", "key not injected")
        status, _, data = request("/api", "POST", {"Content-Type": "application/json"}, b'{"a":1}')
        payload = json.loads(data)
        expect(status == 200 and payload["path"] == "/api" and payload["body"] == '{"a":1}', "exact api proxy failed")
        time.sleep(0.02)
        source_file.write_text(json.dumps({"api_key": "new-key"}), encoding="utf-8")
        status, _, data = request("/api/models")
        payload = json.loads(data)
        expect(payload["headers"].get("authorization") == "Bearer new-key", "key rotation not picked up")

        status, _, data = request("/does-not-exist")
        expect(status == 404 and json.loads(data)["ok"] is False, "unknown path should 404")

        phase_b1_jobs(tmp, request)
        phase_b2_jobs(request, http.client.HTTPConnection)
        phase_b3_transfer(tmp, request)
        phase_b4_pack_artifacts(tmp, request)
        phase_b5_protocol(env, request)
        phase_c1_services(tmp, stack, request)
        phase_c2_workbench(tmp, stack, request)
        phase_d1_export(tmp, request)
        phase_d2_sync(tmp, request)
        phase_a_checks(tmp, routes, stack, request)

        print("SMOKE OK")
        return 0
    finally:
        stack("stop", check=False)
        app_srv.shutdown()
        shutil.rmtree(tmp, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
