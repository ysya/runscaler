package versioncheck

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestDownloadURLUsesRunnerAsset(t *testing.T) {
	got := DownloadURL("v1.2.3", "linux", "amd64")
	want := "https://github.com/ysya/runscaler/releases/download/v1.2.3/runner-linux-amd64.tar.gz"
	if got != want {
		t.Errorf("DownloadURL = %q, want %q", got, want)
	}
}

// runnerArchive builds a release archive holding one regular file.
func runnerArchive(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	header := &tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}
	if err := tw.WriteHeader(header); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// serveRelease sends every release download to a local server that answers
// with the given archive and checksums file.
func serveRelease(t *testing.T, archive []byte, checksums string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/checksums.txt"):
			_, _ = io.WriteString(w, checksums)
		case strings.HasSuffix(r.URL.Path, ".tar.gz"):
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	orig := http.DefaultTransport
	http.DefaultTransport = &testTransport{url: srv.URL, transport: orig}
	t.Cleanup(func() { http.DefaultTransport = orig })
}

// installedBinary writes a stand-in for the binary an update replaces.
func installedBinary(t *testing.T) string {
	t.Helper()
	dest := filepath.Join(t.TempDir(), "runner")
	if err := os.WriteFile(dest, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dest
}

func TestUpdateReplacesBinaryWithVerifiedRelease(t *testing.T) {
	archive := runnerArchive(t, "runner", []byte("new-binary"))
	sum := sha256.Sum256(archive)
	serveRelease(t, archive, hex.EncodeToString(sum[:])+"  "+assetName(runtime.GOOS, runtime.GOARCH)+"\n")
	dest := installedBinary(t)

	if err := Update(context.Background(), "v1.2.3", dest); err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new-binary" {
		t.Errorf("installed binary = %q, want %q", got, "new-binary")
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("installed binary mode = %v, want 0755", info.Mode().Perm())
	}
	entries, err := os.ReadDir(filepath.Dir(dest))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("update left %d entries beside the binary, want only the binary", len(entries)-1)
	}
}

func TestUpdateKeepsBinaryWhenChecksumDiffers(t *testing.T) {
	archive := runnerArchive(t, "runner", []byte("new-binary"))
	serveRelease(t, archive, strings.Repeat("0", 64)+"  "+assetName(runtime.GOOS, runtime.GOARCH)+"\n")
	dest := installedBinary(t)

	if err := Update(context.Background(), "v1.2.3", dest); err == nil {
		t.Fatal("Update() succeeded with a checksum that does not match the archive")
	}

	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "old-binary" {
		t.Errorf("binary after a rejected update = %q, want it left as %q", got, "old-binary")
	}
}

func TestDownloadFileEnforcesSizeLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"body at the limit", "0123456789", false},
		{"body one byte over the limit", "0123456789A", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			dest := filepath.Join(t.TempDir(), "download")

			err := downloadFile(context.Background(), dest, srv.URL, 10)

			if (err != nil) != tc.wantErr {
				t.Fatalf("downloadFile() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			got, err := os.ReadFile(dest)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.body {
				t.Errorf("downloaded %q, want %q", got, tc.body)
			}
		})
	}
}

func TestDownloadFileStopsWhenResponseStalls(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)

	orig := downloadTimeout
	downloadTimeout = 100 * time.Millisecond
	defer func() { downloadTimeout = orig }()

	done := make(chan error, 1)
	dest := filepath.Join(t.TempDir(), "download")
	go func() { done <- downloadFile(context.Background(), dest, srv.URL, 1<<20) }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("downloadFile() succeeded on a response that never finished")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("downloadFile() was still waiting on a stalled response after 5s")
	}
}

func TestExtractBinaryEnforcesSizeLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		wantErr bool
	}{
		{"binary at the limit", "0123456789", false},
		{"binary one byte over the limit", "0123456789A", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			archivePath := filepath.Join(dir, "runner.tar.gz")
			if err := os.WriteFile(archivePath, runnerArchive(t, "runner", []byte(tc.content)), 0o600); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(dir, "runner")

			err := extractBinary(archivePath, "runner", dest, 10)

			if (err != nil) != tc.wantErr {
				t.Fatalf("extractBinary() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			got, err := os.ReadFile(dest)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.content {
				t.Errorf("extracted %q, want %q", got, tc.content)
			}
		})
	}
}
