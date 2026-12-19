package wbexec

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeSyncFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readSyncFile(t *testing.T, root, rel string) (string, bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		if os.IsNotExist(err) {
			return "", false
		}
		t.Fatal(err)
	}
	return string(data), true
}

func assertNoSyncTemps(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".wbsync-") {
			t.Fatalf("temporary sync entry left behind: %s", entry.Name())
		}
	}
}

func installFakeRsync(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake rsync shell script requires unix")
	}
	binDir := t.TempDir()
	path := filepath.Join(binDir, "rsync")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	oldPath := os.Getenv("PATH")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+oldPath)
}

func requireRsync(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("rsync"); err != nil {
		t.Skip("rsync not available")
	}
}

func TestSyncLocalPushPullAndSafety(t *testing.T) {
	requireRsync(t)
	s, dir := newTestWbServer(t)
	proj := filepath.Join(dir, "proj")
	remote := filepath.Join(dir, "remote")
	if err := os.MkdirAll(filepath.Join(proj, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(remote, 0o755); err != nil {
		t.Fatal(err)
	}
	writeSyncFile(t, proj, "a.txt", "alpha")
	writeSyncFile(t, proj, "sub/b.txt", "beta")
	writeSyncFile(t, proj, "local.txt", "local-only")
	writeSyncFile(t, remote, "remote.txt", "remote-only")

	rec := doJSON(t, s, http.MethodPost, "/__sync", map[string]any{
		"path":      "proj",
		"remote":    remote,
		"direction": "push",
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("push code=%d body=%s", rec.Code, rec.Body.String())
	}
	var push syncResult
	if err := json.Unmarshal(rec.Body.Bytes(), &push); err != nil {
		t.Fatal(err)
	}
	if !push.OK || push.Tool != "rsync" || push.Direction != "push" || push.Remote != remote {
		t.Fatalf("unexpected push result: %+v", push)
	}
	if push.Summary.Files < 3 || push.Summary.TransferredFiles < 3 || push.Summary.TotalBytes <= 0 {
		t.Fatalf("unexpected push summary: %+v", push.Summary)
	}
	if got, ok := readSyncFile(t, remote, "a.txt"); !ok || got != "alpha" {
		t.Fatalf("pushed a.txt wrong: %q %v", got, ok)
	}
	if got, ok := readSyncFile(t, remote, "remote.txt"); !ok || got != "remote-only" {
		t.Fatalf("push without delete must keep remote-only file: %q %v", got, ok)
	}
	assertNoSyncTemps(t, dir)

	// Pull merges remote changes while keeping local-only files by default.
	writeSyncFile(t, remote, "a.txt", "alpha-remote")
	writeSyncFile(t, remote, "new.txt", "new")
	if err := os.Remove(filepath.Join(remote, "local.txt")); err != nil {
		t.Fatal(err)
	}
	rec = doJSON(t, s, http.MethodPost, "/__sync", map[string]any{
		"path":      proj,
		"remote":    remote,
		"direction": "pull",
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("pull code=%d body=%s", rec.Code, rec.Body.String())
	}
	var pull syncResult
	if err := json.Unmarshal(rec.Body.Bytes(), &pull); err != nil {
		t.Fatal(err)
	}
	if !pull.OK || pull.Direction != "pull" {
		t.Fatalf("unexpected pull result: %+v", pull)
	}
	if got, _ := readSyncFile(t, proj, "a.txt"); got != "alpha-remote" {
		t.Fatalf("pulled a.txt wrong: %q", got)
	}
	if got, ok := readSyncFile(t, proj, "new.txt"); !ok || got != "new" {
		t.Fatalf("new remote file missing after pull: %q %v", got, ok)
	}
	if got, ok := readSyncFile(t, proj, "local.txt"); !ok || got != "local-only" {
		t.Fatalf("pull without delete must keep local-only file: %q %v", got, ok)
	}
	if got, ok := readSyncFile(t, proj, "remote.txt"); !ok || got != "remote-only" {
		t.Fatalf("remote file missing after pull: %q %v", got, ok)
	}
	assertNoSyncTemps(t, dir)

	// delete=true makes the pulled project an exact mirror of the remote.
	if err := os.Remove(filepath.Join(remote, "remote.txt")); err != nil {
		t.Fatal(err)
	}
	rec = doJSON(t, s, http.MethodPost, "/__sync", map[string]any{
		"path":      proj,
		"remote":    remote,
		"direction": "pull",
		"delete":    true,
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("pull delete code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, ok := readSyncFile(t, proj, "local.txt"); ok {
		t.Fatal("pull with delete=true must remove local-only file")
	}
	if _, ok := readSyncFile(t, proj, "remote.txt"); ok {
		t.Fatal("pull with delete=true must remove file missing on remote")
	}
	if got, _ := readSyncFile(t, proj, "sub/b.txt"); got != "beta" {
		t.Fatalf("sub/b.txt wrong after delete pull: %q", got)
	}
	assertNoSyncTemps(t, dir)

	// Dry-run reports changes without touching the destination.
	writeSyncFile(t, remote, "dry.txt", "dry")
	rec = doJSON(t, s, http.MethodPost, "/__sync", map[string]any{
		"path":      proj,
		"remote":    remote,
		"direction": "pull",
		"dry_run":   true,
		"exclude":   []string{"*.log"},
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("dry-run code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, ok := readSyncFile(t, proj, "dry.txt"); ok {
		t.Fatal("dry-run must not modify the project directory")
	}
	var dry syncResult
	if err := json.Unmarshal(rec.Body.Bytes(), &dry); err != nil {
		t.Fatal(err)
	}
	if !dry.DryRun || !dry.OK || strings.TrimSpace(dry.Output) == "" {
		t.Fatalf("unexpected dry-run result: %+v", dry)
	}
}

func TestSyncLocalPushDeleteAndMissingTool(t *testing.T) {
	requireRsync(t)
	s, dir := newTestWbServer(t)
	proj := filepath.Join(dir, "proj")
	dest := filepath.Join(dir, "dest")
	writeSyncFile(t, proj, "a.txt", "a")
	writeSyncFile(t, dest, "stale.txt", "stale")

	rec := doJSON(t, s, http.MethodPost, "/__sync", map[string]any{
		"path": "proj", "remote": dest, "direction": "push", "delete": true,
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("push delete code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, ok := readSyncFile(t, dest, "stale.txt"); ok {
		t.Fatal("local push with delete=true must remove destination-only files")
	}
	if got, ok := readSyncFile(t, dest, "a.txt"); !ok || got != "a" {
		t.Fatalf("local push with delete missing a.txt: %q %v", got, ok)
	}
	assertNoSyncTemps(t, dir)

	// Missing tools fail with 501 before creating any staging directory.
	t.Setenv("PATH", "")
	rec = doJSON(t, s, http.MethodPost, "/__sync", map[string]any{
		"path": "proj", "remote": dest, "direction": "push",
	}, nil)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("missing rsync code=%d want 501 body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "rsync is not installed") {
		t.Fatalf("missing rsync error unclear: %s", rec.Body.String())
	}
	assertNoSyncTemps(t, dir)
}

func TestSyncFailureKeepsDestinationAndCleansStaging(t *testing.T) {
	s, dir := newTestWbServer(t)
	installFakeRsync(t, `
for last in "$@"; do :; done
echo partial > "$last/partial.txt" 2>/dev/null || true
echo "fake rsync failure" >&2
exit 23
`)
	proj := filepath.Join(dir, "proj")
	remote := filepath.Join(dir, "remote")
	dest := filepath.Join(dir, "dest")
	writeSyncFile(t, proj, "keep.txt", "original")
	writeSyncFile(t, remote, "x.txt", "remote")
	writeSyncFile(t, dest, "keep.txt", "destination-original")

	for _, tc := range []struct {
		name string
		body map[string]any
		path string
	}{
		{"pull", map[string]any{"path": "proj", "remote": remote, "direction": "pull"}, proj},
		{"push-local", map[string]any{"path": "proj", "remote": dest, "direction": "push"}, dest},
	} {
		rec := doJSON(t, s, http.MethodPost, "/__sync", tc.body, nil)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s failure code=%d body=%s", tc.name, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "fake rsync failure") {
			t.Fatalf("%s error should include tool output: %s", tc.name, rec.Body.String())
		}
		if _, ok := readSyncFile(t, tc.path, "partial.txt"); ok {
			t.Fatalf("%s failure leaked staged file into destination", tc.name)
		}
		if got, _ := readSyncFile(t, tc.path, "keep.txt"); got != "original" && got != "destination-original" {
			t.Fatalf("%s destination was modified: %q", tc.name, got)
		}
		assertNoSyncTemps(t, dir)
	}
}

func TestSyncTimeoutAndCancel(t *testing.T) {
	s, dir := newTestWbServer(t)
	installFakeRsync(t, `
exec sleep 5
`)
	proj := filepath.Join(dir, "proj")
	remote := filepath.Join(dir, "remote")
	writeSyncFile(t, proj, "keep.txt", "original")
	writeSyncFile(t, remote, "x.txt", "remote")

	s.cfg.SyncTimeout = 150 * time.Millisecond
	started := time.Now()
	rec := doJSON(t, s, http.MethodPost, "/__sync", map[string]any{
		"path": "proj", "remote": remote, "direction": "pull",
	}, nil)
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("timeout code=%d want 504 body=%s", rec.Code, rec.Body.String())
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("timeout took too long: %s", elapsed)
	}
	if got, _ := readSyncFile(t, proj, "keep.txt"); got != "original" {
		t.Fatalf("timeout modified destination: %q", got)
	}
	assertNoSyncTemps(t, dir)

	s.cfg.SyncTimeout = 5 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	body, err := json.Marshal(map[string]any{
		"path": "proj", "remote": remote, "direction": "pull",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/__sync", strings.NewReader(string(body))).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	rec = httptest.NewRecorder()
	started = time.Now()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestTimeout {
		t.Fatalf("cancel code=%d want 408 body=%s", rec.Code, rec.Body.String())
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("cancel took too long: %s", elapsed)
	}
	if got, _ := readSyncFile(t, proj, "keep.txt"); got != "original" {
		t.Fatalf("cancel modified destination: %q", got)
	}
	assertNoSyncTemps(t, dir)
}

func TestSyncValidationTokenAndAlias(t *testing.T) {
	requireRsync(t)
	s, dir := newTestWbServer(t)
	proj := filepath.Join(dir, "proj")
	remote := filepath.Join(dir, "remote")
	writeSyncFile(t, proj, "a.txt", "a")
	if err := os.MkdirAll(remote, 0o755); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		body map[string]any
		code int
	}{
		{"empty path", map[string]any{"remote": remote}, 400},
		{"empty remote", map[string]any{"path": "proj"}, 400},
		{"bad direction", map[string]any{"path": "proj", "remote": remote, "direction": "sideways"}, 400},
		{"bad tool", map[string]any{"path": "proj", "remote": remote, "tool": "magic"}, 400},
		{"bad exclude", map[string]any{"path": "proj", "remote": remote, "exclude": []string{""}}, 400},
		{"newline exclude", map[string]any{"path": "proj", "remote": remote, "exclude": []string{"a\nb"}}, 400},
		{"leading dash remote", map[string]any{"path": "proj", "remote": "--rsh=evil"}, 400},
		{"bad ssh port", map[string]any{"path": "proj", "remote": remote, "ssh_port": 70000}, 400},
		{"unsupported scheme", map[string]any{"path": "proj", "remote": "ftp://host/x"}, 400},
		{"rsync url password", map[string]any{"path": "proj", "remote": "rsync://user:secret@host/mod"}, 400},
		{"ssh url password", map[string]any{"path": "proj", "remote": "ssh://user:secret@host/path"}, 400},
		{"ssh remote auth", map[string]any{"path": "proj", "remote": "ssh://user@host/path", "auth": map[string]string{"password": "x"}}, 400},
		{"s3 missing bucket", map[string]any{"path": "proj", "remote": "s3:///prefix"}, 400},
		{"s3 bad auth key", map[string]any{"path": "proj", "remote": "s3://bucket/p", "auth": map[string]string{"nope": "x"}}, 400},
		{"s3 config conflict", map[string]any{"path": "proj", "remote": "s3://bucket/p", "config": "config"}, 400},
		{"auth newline", map[string]any{"path": "proj", "remote": "s3://bucket/p", "auth": map[string]string{"secret_access_key": "a\nb"}}, 400},
		{"overlap local remote", map[string]any{"path": "proj", "remote": filepath.Join(proj, "sub"), "direction": "push"}, 400},
		{"missing project push", map[string]any{"path": "missing", "remote": remote, "direction": "push"}, 404},
		{"missing remote local pull", map[string]any{"path": "proj", "remote": filepath.Join(dir, "nope"), "direction": "pull"}, 404},
		{"rclone config missing", map[string]any{"path": "proj", "remote": "myremote:path", "config": "missing.conf"}, 400},
	}
	for _, tc := range cases {
		rec := doJSON(t, s, http.MethodPost, "/__sync", tc.body, nil)
		if rec.Code != tc.code {
			t.Errorf("%s: code=%d want %d body=%s", tc.name, rec.Code, tc.code, rec.Body.String())
		}
	}

	// Pull target must exist as a directory if present; push requires a directory.
	filePath := filepath.Join(dir, "plain.txt")
	writeSyncFile(t, dir, "plain.txt", "x")
	rec := doJSON(t, s, http.MethodPost, "/__sync", map[string]any{
		"path": "plain.txt", "remote": remote, "direction": "push",
	}, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("push file path code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, s, http.MethodPost, "/__sync", map[string]any{
		"path": "plain.txt", "remote": remote, "direction": "pull",
	}, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("pull into file path code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filePath); err != nil {
		t.Fatal(err)
	}

	// Token protection and /sync alias.
	s.cfg.Token = "secret"
	rec = doJSON(t, s, http.MethodPost, "/__sync", map[string]any{"path": "proj", "remote": remote}, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token code=%d want 401", rec.Code)
	}
	rec = doJSON(t, s, http.MethodPost, "/sync", map[string]any{
		"path": "proj", "remote": remote, "direction": "push",
	}, map[string]string{"X-Exec-Token": "secret"})
	if rec.Code != http.StatusOK {
		t.Fatalf("alias sync with token code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSyncRemoteAdapter(t *testing.T) {
	s, dir := newTestWbServer(t)
	keyPath := filepath.Join(dir, "id_test")
	writeSyncFile(t, dir, "id_test", "key")

	target, err := s.prepareSyncTarget(&syncRequest{Remote: "ssh://alice@example.com:2222/workspace/proj", Direction: "push"})
	if err != nil {
		t.Fatal(err)
	}
	if target.tool != "rsync" || target.remote != "alice@example.com:/workspace/proj" {
		t.Fatalf("unexpected ssh target: %+v", target)
	}
	if !strings.Contains(target.rsh, "BatchMode=yes") || !strings.Contains(target.rsh, "-p 2222") {
		t.Fatalf("unexpected ssh rsh: %q", target.rsh)
	}

	target, err = s.prepareSyncTarget(&syncRequest{
		Remote: "user@example.com:/srv/proj", SSHKey: keyPath, SSHPort: 2200, Direction: "push",
	})
	if err != nil {
		t.Fatal(err)
	}
	if target.tool != "rsync" || target.remote != "user@example.com:/srv/proj" {
		t.Fatalf("unexpected scp target: %+v", target)
	}
	if !strings.Contains(target.rsh, "-i "+quoteRsyncRshArg(keyPath)) || !strings.Contains(target.rsh, "-p 2200") {
		t.Fatalf("unexpected rsh with key/port: %q", target.rsh)
	}

	target, err = s.prepareSyncTarget(&syncRequest{
		Remote: "rsync://host/module/proj",
		Auth:   map[string]string{"user": "alice", "password": "secret-password"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if target.tool != "rsync" || !strings.HasPrefix(target.remote, "rsync://alice@host/module/proj") {
		t.Fatalf("unexpected rsync url target: %+v", target)
	}
	if target.env["RSYNC_PASSWORD"] != "secret-password" || strings.Contains(target.display, "secret") {
		t.Fatalf("rsync password env/display wrong: %+v", target)
	}

	target, err = s.prepareSyncTarget(&syncRequest{
		Remote: "host::module/path",
		Auth:   map[string]string{"password": "pw"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if target.tool != "rsync" || target.remote != "host::module/path" || target.env["RSYNC_PASSWORD"] != "pw" {
		t.Fatalf("unexpected rsync daemon target: %+v", target)
	}

	target, err = s.prepareSyncTarget(&syncRequest{
		Remote: "s3://bucket/prefix", Tool: "rclone",
		Auth: map[string]string{
			"access_key_id":     "AKID",
			"secret_access_key": "TOPSECRET",
			"region":            "us-east-1",
			"endpoint":          "https://s3.example.com",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if target.tool != "rclone" || target.remote != "wb-sync:bucket/prefix" || target.configPath != "" || target.tempConfig == "" {
		t.Fatalf("unexpected s3 target: %+v", target)
	}
	configBytes, err := os.ReadFile(target.tempConfig)
	if err != nil {
		t.Fatal(err)
	}
	configText := string(configBytes)
	for _, want := range []string{"[wb-sync]", "type = s3", "provider = Other", "env_auth = false",
		"access_key_id = AKID", "secret_access_key = TOPSECRET", "region = us-east-1",
		"endpoint = https://s3.example.com"} {
		if !strings.Contains(configText, want) {
			t.Fatalf("temporary rclone config missing %q:\n%s", want, configText)
		}
	}
	tempPath := target.tempConfig
	target.cleanup()
	if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
		t.Fatalf("temporary rclone config not removed: %v", err)
	}

	target, err = s.prepareSyncTarget(&syncRequest{
		Remote: "sftp://alice@host:2222/srv/proj",
		Auth:   map[string]string{"key_file": keyPath},
	})
	if err != nil {
		t.Fatal(err)
	}
	if target.tool != "rclone" || target.remote != "wb-sync:/srv/proj" {
		t.Fatalf("unexpected sftp target: %+v", target)
	}
	configBytes, err = os.ReadFile(target.tempConfig)
	if err != nil {
		t.Fatal(err)
	}
	configText = string(configBytes)
	for _, want := range []string{"type = sftp", "host = host", "user = alice", "port = 2222", "key_file = " + keyPath} {
		if !strings.Contains(configText, want) {
			t.Fatalf("temporary sftp config missing %q:\n%s", want, configText)
		}
	}
	target.cleanup()

	target, err = s.prepareSyncTarget(&syncRequest{
		Remote:  "sftp://alice@host/srv/proj",
		SSHKey:  keyPath,
		SSHPort: 2201,
	})
	if err != nil {
		t.Fatal(err)
	}
	if target.tool != "rclone" || target.remote != "wb-sync:/srv/proj" {
		t.Fatalf("unexpected sftp ssh_key target: %+v", target)
	}
	configBytes, err = os.ReadFile(target.tempConfig)
	if err != nil {
		t.Fatal(err)
	}
	configText = string(configBytes)
	for _, want := range []string{"type = sftp", "port = 2201", "key_file = " + keyPath, "use_agent = false"} {
		if !strings.Contains(configText, want) {
			t.Fatalf("temporary sftp ssh_key config missing %q:\n%s", want, configText)
		}
	}
	target.cleanup()

	for _, tc := range []struct{ remote, want string }{
		{"myremote:path", "rclone"},
		{"example.com:/srv/p", "rsync"},
		{"user@host:path", "rsync"},
		{filepath.Join(dir, "local"), "rsync"},
	} {
		target, err := s.prepareSyncTarget(&syncRequest{Remote: tc.remote})
		if err != nil {
			t.Fatalf("%s: %v", tc.remote, err)
		}
		if target.tool != tc.want {
			t.Fatalf("%s: tool=%s want %s", tc.remote, target.tool, tc.want)
		}
		target.cleanup()
	}

	// Secret values and URL credentials must be redacted from tool output.
	req := &syncRequest{
		Remote: "rsync://user:secret@host/mod",
		Auth:   map[string]string{"password": "pw-secret"},
	}
	target = &syncTarget{display: redactSyncRemote(req.Remote)}
	redacted := redactSyncText("failed rsync://user:secret@host/mod with pw-secret and s3://key:tok@host/x", req, target)
	for _, secret := range []string{"secret@", "pw-secret", "key:tok@"} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("secret %q leaked in redacted output: %s", secret, redacted)
		}
	}
}

func TestSyncSummaryParsing(t *testing.T) {
	rsyncText := `Number of files: 5 (reg: 4, dir: 1)
Number of created files: 2 (reg: 1, dir: 1)
Number of deleted files: 1
Number of regular files transferred: 3
Total file size: 1,234 bytes
Total transferred file size: 567 bytes
Literal data: 500 bytes
total size is 1,234  speedup is 2.47`
	rs := parseRsyncSummary(rsyncText)
	want := syncSummary{Files: 5, Created: 2, Deleted: 1, TransferredFiles: 3,
		TotalBytes: 1234, TransferredBytes: 567, LiteralBytes: 500, Speedup: 2.47}
	if rs != want {
		t.Fatalf("rsync summary=%+v want %+v", rs, want)
	}

	rcloneText := `2026/01/01 INFO  : Transferred:   	  1.500 KiB / 2 KiB, 75%, 1 KiB/s, ETA 0s
2026/01/01 INFO  : Transferred:   	    3 / 4, 75%
2026/01/01 INFO  : Deleted:       1 (files)
2026/01/01 INFO  : Checks:        5 / 5, 100%
`
	rc := parseRcloneSummary(rcloneText)
	if rc.TransferredBytes != 1536 || rc.TotalBytes != 2048 || rc.TransferredFiles != 3 ||
		rc.Files != 4 || rc.Deleted != 1 || rc.Checks != 5 {
		t.Fatalf("rclone summary=%+v", rc)
	}
}
