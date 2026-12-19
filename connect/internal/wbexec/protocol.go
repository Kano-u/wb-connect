package wbexec

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

const maxDecodedCommandBytes = 1 << 20 // 1 MiB of shell text

// capabilities reports optional protocol features to clients probing /healthz
// or /__capabilities.
func capabilities() []string {
	return []string{
		"cmd_gzip_base64",
		"upload_sha256",
		"download_range",
		"pack",
		"snapshot_export",
		"job_artifacts",
		"project_sync",
	}
}

// decodeGzipBase64Command decodes a gzip-compressed, base64-encoded command
// sent in the cmd_gzip_base64 field (WAF-compatible request protocol).
func decodeGzipBase64Command(encoded string, maxBytes int64) (string, error) {
	trimmed := strings.TrimSpace(encoded)
	if trimmed == "" {
		return "", errors.New("must be a non-empty string")
	}
	raw, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(trimmed)
		if err != nil {
			return "", fmt.Errorf("not valid base64: %v", err)
		}
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return "", fmt.Errorf("not valid gzip: %v", err)
	}
	defer gz.Close()
	data, err := io.ReadAll(io.LimitReader(gz, maxBytes+1))
	if err != nil {
		return "", fmt.Errorf("cannot decompress gzip: %v", err)
	}
	if int64(len(data)) > maxBytes {
		return "", fmt.Errorf("decoded command exceeds %d bytes", maxBytes)
	}
	if !utf8.Valid(data) {
		return "", errors.New("decoded command is not valid UTF-8")
	}
	cmd := string(data)
	if strings.TrimSpace(cmd) == "" {
		return "", errors.New("decoded command is empty")
	}
	return cmd, nil
}
