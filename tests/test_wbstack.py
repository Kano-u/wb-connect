#!/usr/bin/env python3
"""Unit tests for bin/wbstack (cross-platform; nginx is not required).

Run from the repository root:

    python3 -m unittest discover -s tests -v
"""

import contextlib
import http.client
import importlib.machinery
import importlib.util
import io
import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent


def load_wbstack():
    loader = importlib.machinery.SourceFileLoader("wbstack", str(REPO / "bin" / "wbstack"))
    spec = importlib.util.spec_from_loader("wbstack", loader)
    module = importlib.util.module_from_spec(spec)
    loader.exec_module(module)
    return module


wbstack = load_wbstack()


class StackFixture(unittest.TestCase):
    """Isolated config, routes dir and state dir for each test."""

    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix="wbstack-test-"))
        self.addCleanup(shutil.rmtree, self.tmp, ignore_errors=True)
        self.routes = self.tmp / "routes.d"
        self.routes.mkdir()
        self.state = self.tmp / "state"
        self.hooks = self.tmp / "hooks.json"
        self.hooks.write_text(json.dumps({"hooks": {}}), encoding="utf-8")
        self.cfg_path = self.tmp / "wb.env"
        self.cfg_path.write_text(
            "\n".join([
                "WB_BIND=127.0.0.1",
                "WB_PORT=39000",
                "WB_STATE_DIR=%s" % self.state,
                "ROUTES_DIR=%s" % self.routes,
                "EDGE_HOOKS_FILE=%s" % self.hooks,
                "SANDBOX_HOST=test.example",
                "WB_WORKDIR=%s" % self.tmp,
            ]) + "\n",
            encoding="utf-8",
        )
        self.cfg = wbstack.load_config(str(self.cfg_path))

    def write_route(self, name, text):
        (self.routes / name).write_text(text, encoding="utf-8")

    def build(self):
        return wbstack.build_config(self.cfg)


class ConfigLoadingTests(StackFixture):
    def test_config_file_values_win_over_inherited_env(self):
        path = self.tmp / "precedence.env"
        path.write_text("WB_BIND=0.0.0.0\nWB_PORT=3000\n", encoding="utf-8")
        backup = {name: os.environ.get(name) for name in ("WB_BIND", "WB_PORT", "WB_DIAG_TIMEOUT")}
        os.environ["WB_BIND"] = "127.0.0.1"
        os.environ["WB_PORT"] = "3101"
        os.environ["WB_DIAG_TIMEOUT"] = "9"
        try:
            cfg = wbstack.load_config(str(path))
        finally:
            for name, value in backup.items():
                if value is None:
                    os.environ.pop(name, None)
                else:
                    os.environ[name] = value
        self.assertEqual(cfg["WB_BIND"], "0.0.0.0")
        self.assertEqual(cfg["WB_PORT"], "3000")
        self.assertEqual(cfg["WB_DIAG_TIMEOUT"], "9")

    def test_snapshot_timeout_default_and_wbexec_passthrough(self):
        self.assertEqual(self.cfg["WB_SNAPSHOT_TIMEOUT"], "600")
        self.assertEqual(self.cfg["WB_SYNC_TIMEOUT"], "600")
        self.assertEqual(self.cfg["WB_SYNC_RCLONE_CONFIG"], "")
        self.cfg["WB_SNAPSHOT_TIMEOUT"] = "123"
        self.cfg["WB_SYNC_TIMEOUT"] = "321"
        self.cfg["WB_SYNC_RCLONE_CONFIG"] = "/etc/wbsync/rclone.conf"
        captured = {}
        original_start = wbstack.start_service
        original_go_bin = wbstack.go_bin

        def fake_start_service(cfg, name, cmd, extra_env, marker):
            captured["name"] = name
            captured["env"] = dict(extra_env)
            return 12345

        wbstack.start_service = fake_start_service
        wbstack.go_bin = lambda cfg, key, default: "wbexec"
        try:
            wbstack.start_wbexec(self.cfg)
        finally:
            wbstack.start_service = original_start
            wbstack.go_bin = original_go_bin
        self.assertEqual(captured["name"], "wbexec")
        self.assertEqual(captured["env"]["WB_SNAPSHOT_TIMEOUT"], "123")
        self.assertEqual(captured["env"]["WB_SYNC_TIMEOUT"], "321")
        self.assertEqual(captured["env"]["WB_SYNC_RCLONE_CONFIG"], "/etc/wbsync/rclone.conf")


class RenderAndHashTests(StackFixture):
    def test_hash_is_stable_and_covers_routes(self):
        self.write_route("app.conf", "location /app/ { proxy_pass http://127.0.0.1:8080/; }\n")
        first = self.build()
        second = self.build()
        self.assertRegex(first.digest, r"^[0-9a-f]{64}$")
        self.assertEqual(first.digest, second.digest)
        self.assertIn('add_header X-WB-Config "%s" always;' % first.digest, first.files["nginx.conf"])
        self.assertIn("rendered-routes.d/app.conf", first.files)
        self.assertIn("root-default.conf", first.files)

        self.write_route("app.conf", "location /app/ { proxy_pass http://127.0.0.1:8081/; }\n")
        third = self.build()
        self.assertNotEqual(first.digest, third.digest)

    def test_render_writes_state_and_drops_stale_routes(self):
        self.write_route("a.conf", "location /a/ { proxy_pass http://127.0.0.1:8080/; }\n")
        built = wbstack.render(self.cfg)
        self.assertTrue((self.state / "nginx.conf").exists())
        self.assertTrue((self.state / "rendered-routes.d" / "a.conf").exists())
        self.assertTrue((self.state / "sw.js").exists())
        self.assertEqual(wbstack.disk_hash(self.cfg), built.digest)
        self.assertIsNone(wbstack.effective_hash(self.cfg))

        (self.routes / "a.conf").unlink()
        wbstack.render(self.cfg)
        self.assertFalse((self.state / "rendered-routes.d" / "a.conf").exists())

    def test_placeholder_error_names_file_and_line(self):
        self.write_route("bad.conf", "location /x/ {\n    proxy_pass http://127.0.0.1:@@APP_PORT@@/;\n}\n")
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        message = str(ctx.exception)
        self.assertIn("@@APP_PORT@@", message)
        self.assertIn("bad.conf:2", message)

        self.cfg["APP_PORT"] = "8080"
        built = self.build()
        self.assertIn("127.0.0.1:8080", built.files["rendered-routes.d/bad.conf"])

    def test_jobs_dir_defaults_to_state_and_allows_override(self):
        self.assertEqual(wbstack.jobs_dir(self.cfg), self.state / "jobs")
        self.cfg["WB_JOBS_DIR"] = "custom/jobs"
        self.assertEqual(wbstack.jobs_dir(self.cfg), (REPO / "custom/jobs").resolve())
        self.cfg["WB_JOBS_DIR"] = str(self.tmp / "jobs2")
        self.assertEqual(wbstack.jobs_dir(self.cfg), self.tmp / "jobs2")

    def test_config_hash_placeholder_rejected_in_routes(self):
        self.write_route("a.conf", "location /a/ { return 200 @@CONFIG_HASH@@; }\n")
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        self.assertIn("only available", str(ctx.exception))


class LintTests(StackFixture):
    def test_duplicate_locations_across_files_are_rejected(self):
        self.write_route("a.conf", "location /dup/ { proxy_pass http://127.0.0.1:8080/; }\n")
        self.write_route("b.conf", "location /dup/ { proxy_pass http://127.0.0.1:8081/; }\n")
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        message = str(ctx.exception)
        self.assertIn('duplicate location "/dup/"', message)
        self.assertIn("a.conf", message)
        self.assertIn("b.conf", message)

    def test_control_plane_location_cannot_be_overridden(self):
        self.write_route("a.conf", "location = /healthz { return 200 x; }\n")
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        message = str(ctx.exception)
        self.assertIn('duplicate location "/healthz"', message)
        self.assertIn("edge/nginx.conf.tmpl", message)

    def test_distinct_modifiers_and_nested_locations_are_allowed(self):
        self.write_route(
            "a.conf",
            "location = /api { return 200 x; }\n"
            "location /api/ { proxy_pass http://127.0.0.1:8080/; }\n"
            "location /app/ {\n    location /app/inner/ { return 200 y; }\n}\n",
        )
        self.build()

    def test_http_only_directive_in_route_is_rejected(self):
        self.write_route("a.conf", "upstream backend { server 127.0.0.1:8080; }\n")
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        message = str(ctx.exception)
        self.assertIn('directive "upstream" is not allowed here', message)
        self.assertIn("a.conf:1", message)

    def test_unbalanced_braces_are_rejected(self):
        self.write_route("a.conf", "location /x/ {\n    return 200 ok;\n")
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        self.assertIn("a.conf", str(ctx.exception))
        self.assertIn('"}"', str(ctx.exception))

    def test_ignored_files_and_undeclared_auth_request_are_warnings(self):
        self.write_route("app.conf", "location /app/ {\n    auth_request /_internal/login;\n}\n")
        (self.routes / "app.conf.bak").write_text("x", encoding="utf-8")
        built = self.build()
        joined = "\n".join(built.warnings)
        self.assertIn("app.conf.bak", joined)
        self.assertIn("auth_request /_internal/login", joined)
        self.assertIn("not declared in hooks file", joined)

        self.hooks.write_text(json.dumps({
            "hooks": {"/_internal/login": {"type": "cookie-login", "token_file": "/tmp/x"}}
        }), encoding="utf-8")
        self.write_route(
            "app.conf",
            "location = /_internal/login {\n    internal;\n"
            "    proxy_pass http://edge_helper_upstream/_internal/login;\n}\n"
            "location /app/ {\n    auth_request /_internal/login;\n}\n",
        )
        built = self.build()
        joined = "\n".join(built.warnings)
        self.assertNotIn("not declared in hooks file", joined)
        self.assertNotIn("has no matching location", joined)

    def test_invalid_hooks_json_is_rejected(self):
        self.hooks.write_text("{not json", encoding="utf-8")
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        self.assertIn("hooks file is not valid JSON", str(ctx.exception))


class NginxOutputMappingTests(StackFixture):
    def test_nginx_errors_point_at_source_files(self):
        self.write_route("app.conf", "location /a/ {\n    proxy_pass http://127.0.0.1:8080/;\n}\n")
        built = wbstack.render(self.cfg)

        route_output = 'nginx: [emerg] unknown directive "prox_pass" in %s:3' % (
            built.routes_dir / "app.conf")
        described = wbstack.describe_nginx_output(route_output, built)
        self.assertIn("source %s:3" % (self.routes / "app.conf"), described)

        template_output = 'nginx: [emerg] unknown directive "foo" in %s:99' % built.conf
        described = wbstack.describe_nginx_output(template_output, built)
        self.assertIn("source edge/nginx.conf.tmpl:99", described)

        unrelated = 'nginx: [emerg] something else in /etc/other.conf:5'
        self.assertEqual(wbstack.describe_nginx_output(unrelated, built), unrelated)


class StatusFileTests(StackFixture):
    def test_status_file_records_versions_without_secrets(self):
        self.cfg["WB_EXEC_TOKEN"] = "super-secret-token"
        built = wbstack.render(self.cfg)
        wbstack.record_render(self.cfg, built)
        status_text = (self.state / "status.json").read_text(encoding="utf-8")
        self.assertNotIn("super-secret-token", status_text)
        status = json.loads(status_text)
        self.assertEqual(status["config_hash"], built.digest)
        self.assertEqual(status["config_file"], str(built.conf))
        self.assertIn("rendered_at", status)

    def test_health_reports_config_logs_disk_without_environment(self):
        os.environ["WB_SUPER_SECRET_FOR_TEST"] = "secret-value-xyz"
        try:
            buffer = io.StringIO()
            with contextlib.redirect_stdout(buffer):
                wbstack.cmd_health(self.cfg, None)
        finally:
            os.environ.pop("WB_SUPER_SECRET_FOR_TEST", None)
        text = buffer.getvalue()
        self.assertNotIn("secret-value-xyz", text)
        data = json.loads(text)
        for key in ("ok", "pids", "services", "config", "logs", "disk", "system"):
            self.assertIn(key, data)
        self.assertEqual(data["services"]["nginx"]["running"], False)
        self.assertIsNone(data["config"]["hash_effective"])
        self.assertIn("total_bytes", data["logs"])
        self.assertIn("filesystems", data["disk"])

    def test_config_state_flags_pending_reload(self):
        built = wbstack.render(self.cfg)
        services = {
            "nginx": {"running": True, "pid": 1, "health": "ok"},
            "wbexec": {"running": True, "pid": 2, "health": "ok"},
            "edge": {"running": True, "pid": 3, "health": "ok"},
        }
        original = wbstack.effective_hash
        wbstack.effective_hash = lambda cfg: "0" * 64
        try:
            state = wbstack.config_state(self.cfg, services)
        finally:
            wbstack.effective_hash = original
        self.assertTrue(state["pending_reload"])
        self.assertEqual(state["hash_sources"], built.digest)
        self.assertEqual(state["hash_disk"], built.digest)
        self.assertIn("PENDING", wbstack.format_config_line(state))


class LogRotationTests(StackFixture):
    def test_rotate_log_file_skips_small_and_bounds_history(self):
        self.state.mkdir(parents=True, exist_ok=True)
        path = self.state / "wbexec.log"
        path.write_bytes(b"x" * 100)
        self.assertFalse(wbstack.rotate_log_file(path, 1000, 3))
        self.assertTrue(path.exists())
        self.assertTrue(path.stat().st_size == 100)

        self.assertTrue(wbstack.rotate_log_file(path, 50, 2))
        self.assertFalse(path.exists())
        self.assertTrue(Path(str(path) + ".1").exists())

        for _ in range(5):
            path.write_bytes(b"y" * 60)
            self.assertTrue(wbstack.rotate_log_file(path, 50, 2))
        names = sorted(item.name for item in self.state.iterdir() if item.name.startswith("wbexec.log"))
        self.assertEqual(names, ["wbexec.log.1", "wbexec.log.2"])

    def test_log_summary_stays_within_limit(self):
        self.state.mkdir(parents=True, exist_ok=True)
        (self.state / "nginx-access.log").write_bytes(b"a" * 1000)
        (self.state / "nginx-access.log.1").write_bytes(b"a" * 500)
        summary = wbstack.log_summary(self.cfg)
        self.assertEqual(summary["total_bytes"], 1500)
        self.assertGreater(summary["limit_bytes"], 1500)


class DiagnosticsTests(StackFixture):
    def test_diagnostics_structure_without_network(self):
        report = wbstack.diagnose(self.cfg, timeout=0.5, include_network=False)
        for name in ("cpu", "memory", "disk", "inodes", "ports", "processes", "services"):
            self.assertIn(name, report["checks"])
            self.assertIn(report["checks"][name]["status"], ("ok", "fail", "skipped"))
        self.assertNotIn("dns", report["checks"])
        self.assertIn("summary", report)
        self.assertIn("elapsed_ms", report)

    def test_diagnostics_network_checks_degrade_gracefully(self):
        self.cfg["WB_DIAG_HTTP_URL"] = "http://127.0.0.1:1/"
        self.cfg["WB_DIAG_HTTPS_URL"] = "https://127.0.0.1:1/"
        self.cfg["WB_DIAG_DNS_HOST"] = "localhost"
        proxy_names = ("http_proxy", "https_proxy", "all_proxy", "no_proxy")
        backup = {name: os.environ.pop(name) for name in proxy_names if name in os.environ}
        try:
            report = wbstack.diagnose(self.cfg, timeout=1.0, include_network=True)
        finally:
            os.environ.update(backup)
        for name in ("dns", "http", "https", "easytier"):
            self.assertIn(name, report["checks"])
            self.assertIn(report["checks"][name]["status"], ("ok", "fail", "skipped"))
        self.assertEqual(report["checks"]["http"]["status"], "fail")
        self.assertIn("error", report["checks"]["http"])
        self.assertEqual(report["ok"], False)

    def test_diagnostics_does_not_dump_environment(self):
        os.environ["WB_SUPER_SECRET_FOR_TEST"] = "secret-value-xyz"
        self.cfg["WB_DIAG_HTTP_URL"] = "http://127.0.0.1:1/"
        self.cfg["WB_DIAG_HTTPS_URL"] = "https://127.0.0.1:1/"
        self.cfg["WB_DIAG_DNS_HOST"] = "localhost"
        try:
            report = wbstack.diagnose(self.cfg, timeout=0.5, include_network=True)
        finally:
            os.environ.pop("WB_SUPER_SECRET_FOR_TEST", None)
        self.assertNotIn("secret-value-xyz", json.dumps(report))

    def test_tcp_probe_has_timeout(self):
        started = time.monotonic()
        result = wbstack.tcp_probe("127.0.0.1:1", 0.5)
        self.assertIn(result["tcp"], ("refused", "error", "timeout"))
        self.assertLess(time.monotonic() - started, 5)

    def test_route_upstreams_are_extracted(self):
        self.write_route("app.conf", "\n".join([
            "location /a/ { proxy_pass http://127.0.0.1:8080/; }",
            "location /b/ { proxy_pass http://127.0.0.1:8080/; }",
            "location /c/ { proxy_pass http://wbexec_upstream/; }",
            "location /d/ { proxy_pass https://10.0.0.5/api; }",
            "location /e/ { proxy_pass http://[::1]:9000/; }",
        ]) + "\n")
        built = wbstack.render(self.cfg)
        upstreams = wbstack.route_upstreams(built.routes_dir)
        self.assertEqual(upstreams, [
            {"upstream": "10.0.0.5:443", "routes": ["app.conf"]},
            {"upstream": "127.0.0.1:8080", "routes": ["app.conf"]},
            {"upstream": "[::1]:9000", "routes": ["app.conf"]},
        ])


class ServiceManifestTests(StackFixture):
    def write_manifest(self, services):
        path = self.tmp / "services.json"
        path.write_text(json.dumps({"schema": 2, "services": services}, indent=2), encoding="utf-8")
        self.cfg["SERVICES_FILE"] = str(path)
        return path

    def test_manifest_generates_routes_entries_and_keeps_manual_routes(self):
        self.write_route("manual.conf", "location /manual/ { proxy_pass http://127.0.0.1:8080/; }\n")
        self.hooks.write_text(json.dumps({
            "hooks": {"/_internal/jupyter-auth": {"type": "cookie-login", "token_file": "/tmp/token"}}
        }), encoding="utf-8")
        manifest = self.write_manifest([
            {
                "name": "jupyter",
                "title": "Jupyter Lab",
                "public_paths": ["/jupyter/"],
                "upstream": "127.0.0.1:8888",
                "websocket": True,
                "health": {"type": "http", "url": "http://127.0.0.1:8888/api/status"},
                "auth": {"hook": "/_internal/jupyter-auth"},
                "route": {"mode": "generated"},
            },
            {
                "name": "notes",
                "title": "Notes",
                "public_paths": ["/notes/", "/api/notes/"],
                "upstream": "http://localhost:9999",
                "route": {"mode": "generated"},
            },
        ])

        built = wbstack.render(self.cfg)
        jupyter = built.files["rendered-services.d/jupyter.conf"]
        self.assertIn("location /jupyter/ {", jupyter)
        self.assertIn("auth_request /_internal/jupyter-auth;", jupyter)
        self.assertIn("proxy_pass http://127.0.0.1:8888;", jupyter)
        self.assertIn("proxy_set_header Upgrade $http_upgrade;", jupyter)
        self.assertIn("proxy_set_header Connection $connection_upgrade;", jupyter)
        self.assertIn("proxy_set_header X-Forwarded-Proto https;", jupyter)
        notes = built.files["rendered-services.d/notes.conf"]
        self.assertIn("location /notes/ {", notes)
        self.assertIn("location /api/notes/ {", notes)
        self.assertNotIn("Upgrade", notes)
        self.assertIn('proxy_set_header Connection "";', notes)
        self.assertIn("proxy_pass http://localhost:9999;", notes)

        hooks_conf = built.files["rendered-services.d/_hooks.conf"]
        self.assertIn("location = /_internal/jupyter-auth {", hooks_conf)
        self.assertIn("proxy_pass http://edge_helper_upstream/_internal/jupyter-auth;", hooks_conf)

        # Handwritten routes remain rendered alongside manifest routes.
        self.assertIn("rendered-routes.d/manual.conf", built.files)
        self.assertIn("include %s/*.conf;" % built.services_dir, built.files["nginx.conf"])
        self.assertIn("include %s/*.conf;" % built.routes_dir, built.files["nginx.conf"])
        self.assertTrue((self.state / "rendered-services.d" / "jupyter.conf").exists())
        self.assertTrue((self.state / "rendered-routes.d" / "manual.conf").exists())

        index = json.loads((self.state / "services-index.json").read_text(encoding="utf-8"))
        self.assertEqual(index["schema"], 2)
        self.assertEqual(index["config_hash"], built.digest)
        self.assertEqual(index["source"], str(manifest))
        self.assertEqual([item["name"] for item in index["services"]], ["jupyter", "notes"])
        entry = index["services"][0]
        self.assertEqual(entry["title"], "Jupyter Lab")
        self.assertEqual(entry["public_paths"], ["/jupyter/"])
        self.assertEqual(entry["upstream"], "127.0.0.1:8888")
        self.assertIs(entry["websocket"], True)
        self.assertEqual(entry["health"], {"type": "http", "url": "http://127.0.0.1:8888/api/status"})
        self.assertEqual(entry["auth"], {"hook": "/_internal/jupyter-auth"})
        self.assertEqual(entry["route_mode"], "generated")
        self.assertEqual(entry["generated_route"], "rendered-services.d/jupyter.conf")
        self.assertEqual(index["services"][1]["title"], "Notes")
        self.assertEqual(index["services"][1]["public_paths"], ["/notes/", "/api/notes/"])
        self.assertIsNone(index["services"][1]["health"])
        self.assertIsNone(index["services"][1]["auth"])

        # Config version changes with generated routes and stale files are removed.
        manifest.write_text(json.dumps({"schema": 2, "services": [{
            "name": "notes", "public_paths": ["/notes/"], "upstream": "http://localhost:9999",
            "route": {"mode": "generated"},
        }]}), encoding="utf-8")
        rebuilt = wbstack.render(self.cfg)
        self.assertNotEqual(built.digest, rebuilt.digest)
        self.assertNotIn("rendered-services.d/jupyter.conf", rebuilt.files)
        self.assertFalse((self.state / "rendered-services.d" / "jupyter.conf").exists())
        self.assertFalse((self.state / "rendered-services.d" / "_hooks.conf").exists())

    def test_manual_entries_are_catalog_only_and_may_use_root(self):
        self.hooks.write_text(json.dumps({
            "hooks": {"/_internal/manual-auth": {"type": "cookie-login", "token_file": "/tmp/token"}}
        }), encoding="utf-8")
        manifest = self.write_manifest([
            {
                "name": "rootapp",
                "title": "Root App",
                "public_paths": ["/"],
                "upstream": "127.0.0.1:8001",
                "route": {"mode": "manual"},
            },
            {
                "name": "dsh",
                "public_paths": ["/dsh/"],
                "upstream": "127.0.0.1:8001",
                "websocket": True,
                "auth": {"hook": "/_internal/manual-auth"},
                "route": {"mode": "manual"},
            },
        ])
        built = self.build()
        self.assertFalse(any(name.startswith("rendered-services.d/") for name in built.files))
        self.assertNotIn("rendered-services.d/_hooks.conf", built.files)
        rendered = wbstack.render(self.cfg)
        index = json.loads((self.state / "services-index.json").read_text(encoding="utf-8"))
        self.assertEqual(index["source"], str(manifest))
        self.assertEqual([item["name"] for item in index["services"]], ["rootapp", "dsh"])
        root_entry = index["services"][0]
        self.assertEqual(root_entry["public_paths"], ["/"])
        self.assertEqual(root_entry["route_mode"], "manual")
        self.assertIsNone(root_entry["generated_route"])
        self.assertEqual(index["services"][1]["auth"], {"hook": "/_internal/manual-auth"})
        self.assertNotIn("rendered-services.d/rootapp.conf", rendered.files)

    def test_duplicate_upstream_ports_are_allowed(self):
        self.write_manifest([
            {"name": "first", "public_paths": ["/first/"], "upstream": "127.0.0.1:8888",
             "route": {"mode": "generated"}},
            {"name": "second", "public_paths": ["/second/"], "upstream": "127.0.0.2:8888",
             "route": {"mode": "generated"}},
        ])
        built = self.build()
        self.assertIn("location /first/ {", built.files["rendered-services.d/first.conf"])
        self.assertIn("location /second/ {", built.files["rendered-services.d/second.conf"])

    def test_manifest_null_optional_fields_and_ipv6_upstream(self):
        self.write_manifest([
            {"name": "v6", "public_paths": ["/v6/"], "upstream": "[::1]:9000",
             "title": "IPv6", "websocket": False, "health": None, "auth": None,
             "route": {"mode": "generated"}},
        ])
        built = self.build()
        self.assertIn("proxy_pass http://[::1]:9000;", built.files["rendered-services.d/v6.conf"])
        self.assertEqual(built.services[0]["title"], "IPv6")

    def test_manifest_absent_is_allowed_and_writes_empty_index(self):
        built = wbstack.render(self.cfg)
        self.assertFalse(any(name.startswith("rendered-services.d/") for name in built.files))
        index = json.loads((self.state / "services-index.json").read_text(encoding="utf-8"))
        self.assertEqual(index["schema"], 2)
        self.assertEqual(index["services"], [])
        self.assertEqual(index["config_hash"], built.digest)

        missing = self.tmp / "missing-services.json"
        self.cfg["SERVICES_FILE"] = str(missing)
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        self.assertIn("services manifest not found", str(ctx.exception))
        self.assertIn(str(missing), str(ctx.exception))

    def test_existing_handwritten_hook_location_is_not_regenerated(self):
        self.write_route(
            "login.conf",
            "location = /_internal/login {\n    internal;\n"
            "    proxy_pass http://edge_helper_upstream/_internal/login;\n}\n",
        )
        self.hooks.write_text(json.dumps({
            "hooks": {"/_internal/login": {"type": "cookie-login", "token_file": "/tmp/t"}}
        }), encoding="utf-8")
        self.write_manifest([
            {"name": "app", "public_paths": ["/app/"], "upstream": "127.0.0.1:8080",
             "auth": {"hook": "/_internal/login"}, "route": {"mode": "generated"}},
        ])
        built = self.build()
        self.assertNotIn("rendered-services.d/_hooks.conf", built.files)
        self.assertIn("auth_request /_internal/login;", built.files["rendered-services.d/app.conf"])

    def test_manifest_location_conflict_with_handwritten_route_names_both(self):
        self.write_route("app.conf", "location /app/ { return 200 manual; }\n")
        manifest = self.write_manifest([
            {"name": "app", "public_paths": ["/app/"], "upstream": "127.0.0.1:8080",
             "route": {"mode": "generated"}},
        ])
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        message = str(ctx.exception)
        self.assertIn('duplicate location "/app/"', message)
        self.assertIn('service "app"', message)
        self.assertIn(str(manifest), message)
        self.assertIn("app.conf", message)

    def test_duplicate_names_rejected_with_source_and_services(self):
        manifest = self.write_manifest([
            {"name": "app", "public_paths": ["/one/"], "upstream": "127.0.0.1:8001",
             "route": {"mode": "generated"}},
            {"name": "app", "public_paths": ["/two/"], "upstream": "127.0.0.1:8002",
             "route": {"mode": "generated"}},
        ])
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        message = str(ctx.exception)
        self.assertIn(str(manifest), message)
        self.assertIn('duplicate service name "app"', message)
        self.assertIn("services[0]", message)
        self.assertIn("services[1]", message)

    def test_duplicate_public_paths_rejected_including_trailing_slash_variant(self):
        manifest = self.write_manifest([
            {"name": "alpha", "public_paths": ["/app/"], "upstream": "127.0.0.1:8001",
             "route": {"mode": "manual"}},
            {"name": "beta", "public_paths": ["/app"], "upstream": "127.0.0.1:8002",
             "route": {"mode": "manual"}},
        ])
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        message = str(ctx.exception)
        self.assertIn(str(manifest), message)
        self.assertIn("duplicate public path", message)
        self.assertIn('service "alpha"', message)
        self.assertIn('service "beta"', message)

    def test_duplicate_public_path_within_one_service_rejected(self):
        self.write_manifest([
            {"name": "alpha", "public_paths": ["/app/", "/app"], "upstream": "127.0.0.1:8001",
             "route": {"mode": "manual"}},
        ])
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        message = str(ctx.exception)
        self.assertIn("duplicate public path", message)
        self.assertIn('within service "alpha"', message)

    def test_generated_service_rejects_root_and_reserved_paths(self):
        self.write_manifest([
            {"name": "root", "public_paths": ["/"], "upstream": "127.0.0.1:8001",
             "route": {"mode": "generated"}},
            {"name": "ctl", "public_paths": ["/healthz", "/workbench/x", "/_internal/a", "/__exec", "/__export", "/__sync", "/sync"],
             "upstream": "127.0.0.1:8002", "route": {"mode": "manual"}},
        ])
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        message = str(ctx.exception)
        self.assertIn('generated service cannot own root path "/"', message)
        self.assertIn("reserved by the gateway", message)
        self.assertIn("/healthz", message)
        self.assertIn("/workbench/x", message)
        self.assertIn("/_internal/a", message)
        self.assertIn("/__exec", message)
        self.assertIn("/__export", message)
        self.assertIn("/__sync", message)
        self.assertIn("/sync", message)

    def test_manifest_schema_1_is_rejected_with_migration_hint(self):
        path = self.tmp / "services.json"
        path.write_text(json.dumps({"services": [{
            "name": "old", "path": "/old/", "upstream": "127.0.0.1:8001",
        }]}), encoding="utf-8")
        self.cfg["SERVICES_FILE"] = str(path)
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        message = str(ctx.exception)
        self.assertIn('"schema" must be 2', message)
        self.assertIn('"path" was replaced by "public_paths"', message)

    def test_manifest_validation_errors_name_source_and_entry(self):
        path = self.tmp / "services.json"
        path.write_text("{not json", encoding="utf-8")
        self.cfg["SERVICES_FILE"] = str(path)
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        self.assertIn("not valid JSON", str(ctx.exception))
        self.assertIn(str(path), str(ctx.exception))

        path.write_text(json.dumps({"schema": 2, "services": [
            {"name": "bad name", "title": "", "public_paths": ["relative"],
             "upstream": "127.0.0.1", "websocket": "yes", "extra": 1,
             "health": {"type": "tcp", "url": "x"},
             "auth": {"hook": "no-slash"}, "route": {"mode": "bogus"}},
            "not-an-object",
            {"name": "ok", "public_paths": [], "upstream": "ftp://localhost:21/path",
             "route": {"mode": "manual"}},
        ]}), encoding="utf-8")
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        message = str(ctx.exception)
        self.assertIn(str(path), message)
        self.assertIn("services[0]", message)
        for needle in (
            "invalid service name", "title", "invalid path", "port is required",
            "websocket", "unknown field", "unsupported health type", "auth.hook",
            "route.mode", "must be an object", "scheme must be http or https",
            "public_paths",
        ):
            self.assertIn(needle, message)
        self.assertIn("services[1]", message)
        self.assertIn("services[2]", message)

    def test_unknown_top_level_and_health_url_validation(self):
        path = self.tmp / "services.json"
        path.write_text(json.dumps({
            "schema": 2,
            "service": [],
            "services": [{
                "name": "web", "public_paths": ["/web/"], "upstream": "127.0.0.1:8080",
                "health": {"type": "HTTP", "url": "not-a-url"},
                "route": {"mode": "generated"},
            }],
        }), encoding="utf-8")
        self.cfg["SERVICES_FILE"] = str(path)
        with self.assertRaises(wbstack.ConfigError) as ctx:
            self.build()
        message = str(ctx.exception)
        self.assertIn("unknown top-level field", message)
        self.assertIn("unknown top-level field(s): service", message)
        self.assertIn("invalid health.url", message)


class WorkbenchTests(StackFixture):
    def write_manifest(self, services):
        path = self.tmp / "services.json"
        path.write_text(json.dumps({"schema": 2, "services": services}, indent=2), encoding="utf-8")
        self.cfg["SERVICES_FILE"] = str(path)
        return path

    def start_api(self):
        server = wbstack.ThreadingHTTPServer(
            ("127.0.0.1", 0), wbstack.make_workbench_handler(self.cfg))
        server.daemon_threads = True
        port = server.server_address[1]
        self.cfg["WB_WORKBENCH_BIND"] = "127.0.0.1"
        self.cfg["WB_WORKBENCH_PORT"] = str(port)
        thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True)
        thread.start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        return port

    def api_request(self, port, method, path):
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
        try:
            conn.request(method, path)
            resp = conn.getresponse()
            body = resp.read()
            headers = {key.lower(): value for key, value in resp.getheaders()}
            return resp.status, headers, body
        finally:
            conn.close()

    def test_render_adds_workbench_page_and_api_locations(self):
        built = self.build()
        conf = built.files["nginx.conf"]
        self.assertIn("upstream workbench_upstream {", conf)
        self.assertIn("server 127.0.0.1:3103;", conf)
        self.assertIn("location = /workbench {", conf)
        self.assertIn("location /workbench/api/ {", conf)
        self.assertIn("proxy_pass http://workbench_upstream/api/;", conf)
        self.assertIn("location /workbench/ {", conf)
        self.assertIn("alias %s/;" % (REPO / "edge" / "workbench").as_posix(), conf)
        for name in ("index.html", "style.css", "app.js"):
            path = REPO / "edge" / "workbench" / name
            self.assertTrue(path.is_file() and path.stat().st_size > 0, "missing %s" % path)

    def test_workbench_api_services_health_diagnostics_and_errors(self):
        manifest = self.write_manifest([
            {
                "name": "jupyter",
                "title": "Jupyter Lab",
                "public_paths": ["/jupyter/"],
                "upstream": "127.0.0.1:8888",
                "websocket": True,
                "route": {"mode": "generated"},
            },
            {
                "name": "dsh",
                "public_paths": ["/dsh/"],
                "upstream": "127.0.0.1:3080",
                "route": {"mode": "manual"},
            },
        ])
        port = self.start_api()
        built = wbstack.render(self.cfg)

        status, headers, body = self.api_request(port, "GET", "/healthz")
        self.assertEqual(status, 200)
        self.assertIn("application/json", headers.get("content-type", ""))
        self.assertEqual(json.loads(body)["service"], "wbstack-workbench")

        status, headers, body = self.api_request(port, "GET", "/api/services")
        self.assertEqual(status, 200)
        payload = json.loads(body)
        self.assertTrue(payload["ok"])
        self.assertEqual(payload["schema"], 2)
        self.assertEqual(payload["config_hash"], built.digest)
        self.assertEqual(payload["source"], str(manifest))
        self.assertEqual([item["name"] for item in payload["services"]], ["jupyter", "dsh"])
        self.assertEqual(payload["services"][0]["title"], "Jupyter Lab")
        self.assertEqual(payload["services"][0]["public_paths"], ["/jupyter/"])
        self.assertEqual(payload["services"][0]["route_mode"], "generated")
        self.assertIs(payload["services"][0]["websocket"], True)
        self.assertEqual(payload["services"][1]["route_mode"], "manual")
        self.assertIsNone(payload["services"][1]["generated_route"])

        status, _, body = self.api_request(port, "HEAD", "/api/services")
        self.assertEqual(status, 200)
        self.assertEqual(body, b"")

        status, _, body = self.api_request(port, "GET", "/api/health")
        self.assertEqual(status, 200)
        health = json.loads(body)
        for key in ("ok", "schema", "wbstack_version", "generated_at", "services",
                    "config", "logs", "disk", "system"):
            self.assertIn(key, health)
        for name in ("nginx", "wbexec", "edge", "workbench"):
            self.assertIn(name, health["services"])
        self.assertEqual(health["config"]["hash_sources"], built.digest)
        self.assertEqual(health["config"]["hash_disk"], built.digest)

        status, _, body = self.api_request(port, "GET", "/api/config")
        self.assertEqual(status, 200)
        config = json.loads(body)
        self.assertTrue(config["ok"])
        self.assertEqual(config["hash_sources"], built.digest)

        status, _, body = self.api_request(port, "GET", "/api/diagnostics?network=0&timeout=0.5")
        self.assertEqual(status, 200)
        report = json.loads(body)
        for name in ("cpu", "memory", "disk", "inodes", "ports", "processes", "services"):
            self.assertIn(name, report["checks"])
            self.assertIn(report["checks"][name]["status"], ("ok", "fail", "skipped"))
        self.assertNotIn("dns", report["checks"])
        self.assertIn("summary", report)

        for query, needle in (("timeout=abc", "timeout"), ("timeout=0", "timeout"),
                              ("network=maybe", "network")):
            status, _, body = self.api_request(port, "GET", "/api/diagnostics?" + query)
            self.assertEqual(status, 400, (query, body))
            self.assertFalse(json.loads(body)["ok"])
            self.assertIn(needle, json.loads(body)["error"])

        status, _, body = self.api_request(port, "GET", "/api/nope")
        self.assertEqual(status, 404)
        self.assertFalse(json.loads(body)["ok"])

        status, headers, body = self.api_request(port, "POST", "/api/health")
        self.assertEqual(status, 405)
        self.assertEqual(headers.get("allow"), "GET, HEAD")
        self.assertFalse(json.loads(body)["ok"])

    def test_workbench_api_missing_and_corrupt_index(self):
        self.cfg["SERVICES_FILE"] = ""  # no manifest
        port = self.start_api()
        status, _, body = self.api_request(port, "GET", "/api/services")
        self.assertEqual(status, 200)
        payload = json.loads(body)
        self.assertTrue(payload["ok"])
        self.assertEqual(payload["services"], [])
        self.assertIsNone(payload["config_hash"])

        index = self.state / "services-index.json"
        index.parent.mkdir(parents=True, exist_ok=True)
        index.write_text("{broken", encoding="utf-8")
        status, _, body = self.api_request(port, "GET", "/api/services")
        self.assertEqual(status, 500)
        payload = json.loads(body)
        self.assertFalse(payload["ok"])
        self.assertIn("services index", payload["error"])

    def test_workbench_page_assets_drive_existing_endpoints(self):
        html = (REPO / "edge" / "workbench" / "index.html").read_text(encoding="utf-8")
        script = (REPO / "edge" / "workbench" / "app.js").read_text(encoding="utf-8")
        css = (REPO / "edge" / "workbench" / "style.css").read_text(encoding="utf-8")
        for marker in ("服务入口", "当前状态", "异步任务", "任务日志", "文件上传与下载", "资源与网络诊断"):
            self.assertIn(marker, html)
        self.assertIn('src="app.js"', html)
        self.assertIn('href="style.css"', html)
        for endpoint in ("/workbench/api/services", "/workbench/api/health", "/workbench/api/diagnostics",
                         "/__jobs", "/__upload", "/__download", "/healthz"):
            self.assertIn(endpoint, script)
        self.assertIn("X-Exec-Token", script)
        self.assertIn("--accent", css)
        self.assertNotIn("https://", html + script)

    def test_workbench_is_in_health_logs_and_process_markers(self):
        self.assertEqual(wbstack.bin_marker(self.cfg, "workbench"), "workbench-api")
        self.assertIn("workbench", [name for name, _owner in wbstack.LOGS])
        self.state.mkdir(parents=True, exist_ok=True)
        (self.state / "workbench.log").write_bytes(b"x" * 32)
        summary = wbstack.log_summary(self.cfg)
        self.assertTrue(any(item["name"] == "workbench.log" for item in summary["files"]))
        services = wbstack.probe_services(self.cfg)
        self.assertIn("workbench", services)
        self.assertFalse(services["workbench"]["running"])


class HelpTests(unittest.TestCase):
    def test_help_distinguishes_start_reload_restart(self):
        result = subprocess.run(
            [sys.executable, str(REPO / "bin" / "wbstack"), "--help"],
            text=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            timeout=30,
        )
        self.assertEqual(result.returncode, 0, result.stdout)
        for word in ("start", "reload", "restart", "rotate-logs", "diagnostics", "health"):
            self.assertIn(word, result.stdout)
        self.assertIn("falls back to start", result.stdout)


if __name__ == "__main__":
    unittest.main()
