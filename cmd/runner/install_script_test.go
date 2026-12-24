package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The download stub always exits before extraction/install. These cases never
// download a release, create an account, or touch a real installation.
func TestInstallerScopePreflight(t *testing.T) {
	script, err := filepath.Abs("../../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, osName, uid string
		args              []string
		want              string
	}{
		{"linux default needs root", "Linux", "1000", nil, "requires root"},
		{"linux user", "Linux", "1000", []string{"--user"}, "Downloading runner"},
		{"linux system", "Linux", "0", nil, "Downloading runner"},
		{"root user denied", "Linux", "0", []string{"--scope", "user"}, "actual user without sudo"},
		{"mac user", "Darwin", "1000", nil, "Downloading runner"},
		{"mac system denied", "Darwin", "1000", []string{"--scope=system"}, "user installation only"},
		{"invalid scope", "Linux", "1000", []string{"--scope=other"}, "Invalid scope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			stubs := map[string]string{
				"id":    "#!/bin/sh\necho " + tc.uid + "\n",
				"uname": "#!/bin/sh\nif [ \"$1\" = -s ]; then echo " + tc.osName + "; else echo arm64; fi\n",
				"curl":  "#!/bin/sh\nexit 33\n",
			}
			for name, content := range stubs {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0700); err != nil {
					t.Fatal(err)
				}
			}
			command := exec.Command("/bin/sh", append([]string{script}, tc.args...)...)
			command.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "HOME=" + dir, "RUNNER_VERSION=v-test", "TMPDIR=" + dir}
			out, err := command.CombinedOutput()
			if err == nil || !strings.Contains(string(out), tc.want) {
				t.Fatalf("installer output %q, err=%v; want %q", out, err, tc.want)
			}
		})
	}
}

// The download stub serves a local archive and checksums file, so these cases
// run the real verification and install into a temporary home directory.
func TestInstallerMatchesChecksumByExactFileName(t *testing.T) {
	script, err := filepath.Abs("../../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	binary := []byte("installed-binary")
	if err := tw.WriteHeader(&tar.Header{Name: "runner", Mode: 0o755, Size: int64(len(binary)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binary); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(archive.Bytes())
	sum := hex.EncodeToString(digest[:])
	other := strings.Repeat("0", 64)

	for _, tc := range []struct {
		name, checksums string
		wantInstalled   bool
		wantOutput      string
	}{
		{
			"ignores other files whose names contain the archive name",
			other + "  runner-linux-arm64.tar.gz.sbom\n" + sum + "  runner-linux-arm64.tar.gz\n",
			true, "Installed runner",
		},
		{
			"rejects a checksum listed for another file",
			sum + "  xrunner-linux-arm64.tar.gz\n",
			false, "Checksum not found",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fixtures := t.TempDir()
			if err := os.WriteFile(filepath.Join(fixtures, "archive.tar.gz"), archive.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(fixtures, "checksums.txt"), []byte(tc.checksums), 0600); err != nil {
				t.Fatal(err)
			}
			stubs := map[string]string{
				"id":    "#!/bin/sh\necho 1000\n",
				"uname": "#!/bin/sh\nif [ \"$1\" = -s ]; then echo Linux; else echo arm64; fi\n",
				// Called as: curl -fsSL -o DEST URL
				"curl": "#!/bin/sh\ncase \"$4\" in\n" +
					"*/checksums.txt) cp \"$FIXTURES/checksums.txt\" \"$3\" ;;\n" +
					"*.tar.gz) cp \"$FIXTURES/archive.tar.gz\" \"$3\" ;;\n" +
					"*) exit 22 ;;\nesac\n",
			}
			for name, content := range stubs {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0700); err != nil {
					t.Fatal(err)
				}
			}
			command := exec.Command("/bin/sh", script, "--user")
			command.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "HOME=" + dir, "RUNNER_VERSION=v-test", "TMPDIR=" + dir, "FIXTURES=" + fixtures}
			out, err := command.CombinedOutput()
			if (err == nil) != tc.wantInstalled || !strings.Contains(string(out), tc.wantOutput) {
				t.Fatalf("installer output %q, err=%v; want installed=%v and output containing %q", out, err, tc.wantInstalled, tc.wantOutput)
			}
			installed, err := os.ReadFile(filepath.Join(dir, ".local", "bin", "runner"))
			if tc.wantInstalled {
				if err != nil || string(installed) != "installed-binary" {
					t.Fatalf("installed binary = %q, err=%v; want %q", installed, err, "installed-binary")
				}
			} else if err == nil {
				t.Fatalf("installer wrote a binary (%q) after a failed checksum lookup", installed)
			}
		})
	}
}
