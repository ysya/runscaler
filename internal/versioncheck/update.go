package versioncheck

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Size limits for one release download. A release archive is about 10 MiB
// and its binary about 30 MiB, so these leave room to grow while bounding
// what an unexpected response can write to disk.
const (
	maxChecksumsBytes = 1 << 20
	maxArchiveBytes   = 256 << 20
	maxBinaryBytes    = 512 << 20
)

// downloadTimeout bounds one release download, including reading its body,
// so a stalled connection cannot hang an update. Tests shorten it.
var downloadTimeout = 10 * time.Minute

// assetName returns the release archive filename for a given os/arch.
func assetName(goos, goarch string) string {
	return fmt.Sprintf("runner-%s-%s.tar.gz", goos, goarch)
}

// DownloadURL returns the archive download URL for a given version/os/arch.
func DownloadURL(version, goos, goarch string) string {
	return fmt.Sprintf(
		"https://github.com/%s/releases/download/%s/%s",
		githubRepo, version, assetName(goos, goarch),
	)
}

// ChecksumURL returns the checksums.txt URL for a given version.
func ChecksumURL(version string) string {
	return fmt.Sprintf(
		"https://github.com/%s/releases/download/%s/checksums.txt",
		githubRepo, version,
	)
}

// Update downloads the given release version, verifies its checksum, and
// atomically replaces the running binary. destPath is the path to replace
// (usually the result of os.Executable()).
func Update(ctx context.Context, version string, destPath string) error {
	goos := runtime.GOOS
	goarch := runtime.GOARCH

	archiveName := assetName(goos, goarch)
	archiveURL := DownloadURL(version, goos, goarch)
	checksumURL := ChecksumURL(version)

	tmpDir, err := os.MkdirTemp("", "runner-update-*")
	if err != nil {
		return fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	// Download archive
	archivePath := filepath.Join(tmpDir, archiveName)
	if err := downloadFile(ctx, archivePath, archiveURL, maxArchiveBytes); err != nil {
		return fmt.Errorf("failed to download %s: %w", archiveURL, err)
	}

	// Download checksums
	checksumsPath := filepath.Join(tmpDir, "checksums.txt")
	if err := downloadFile(ctx, checksumsPath, checksumURL, maxChecksumsBytes); err != nil {
		return fmt.Errorf("failed to download checksums: %w", err)
	}

	// Verify checksum
	expected, err := expectedChecksum(checksumsPath, archiveName)
	if err != nil {
		return err
	}
	actual, err := sha256File(archivePath)
	if err != nil {
		return err
	}
	if expected != actual {
		return fmt.Errorf("checksum mismatch: expected %s, got %s", expected, actual)
	}

	// Extract binary from archive
	binaryPath := filepath.Join(tmpDir, "runner")
	if err := extractBinary(archivePath, "runner", binaryPath, maxBinaryBytes); err != nil {
		return fmt.Errorf("failed to extract binary: %w", err)
	}

	// Atomically replace the running binary
	// Write to a temp file in the same directory (same filesystem) so Rename is atomic.
	destDir := filepath.Dir(destPath)
	tmp, err := os.CreateTemp(destDir, ".runner-update-*")
	if err != nil {
		return fmt.Errorf("failed to create temp file in %s: %w", destDir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // clean up if rename fails

	src, err := os.Open(binaryPath)
	if err != nil {
		tmp.Close()
		return err
	}
	defer src.Close()

	if _, err := io.Copy(tmp, src); err != nil {
		tmp.Close()
		return fmt.Errorf("failed to write new binary: %w", err)
	}
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return fmt.Errorf("failed to chmod new binary: %w", err)
	}
	// Flush the new binary to disk before it replaces the old one. Without
	// this, a power loss soon after the rename can leave a truncated binary.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("failed to sync new binary: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	if err := os.Rename(tmpName, destPath); err != nil {
		return fmt.Errorf("failed to replace binary: %w", err)
	}

	return nil
}

// downloadFile saves url to dest. It fails if the body is larger than
// maxBytes or the download takes longer than downloadTimeout.
func downloadFile(ctx context.Context, dest, url string, maxBytes int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}

	client := &http.Client{Timeout: downloadTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}

	return writeLimited(dest, resp.Body, maxBytes)
}

// writeLimited creates dest from src. It fails if src holds more than
// maxBytes, or if the file cannot be written and closed cleanly.
func writeLimited(dest string, src io.Reader, maxBytes int64) error {
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(src, maxBytes+1))
	if err != nil {
		f.Close()
		return err
	}
	if n > maxBytes {
		f.Close()
		return fmt.Errorf("%s is larger than the %d byte limit", filepath.Base(dest), maxBytes)
	}
	return f.Close()
}

func expectedChecksum(checksumsPath, archiveName string) (string, error) {
	data, err := os.ReadFile(checksumsPath)
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == archiveName {
			return fields[0], nil
		}
	}
	return "", fmt.Errorf("checksum not found for %s", archiveName)
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// extractBinary writes the regular file named binaryName in the archive to
// destPath. It fails if that file is larger than maxBytes.
func extractBinary(archivePath, binaryName, destPath string, maxBytes int64) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if filepath.Base(hdr.Name) != binaryName {
			continue
		}

		return writeLimited(destPath, tr, maxBytes)
	}
	return fmt.Errorf("binary %q not found in archive", binaryName)
}
