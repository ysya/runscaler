package provider

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// writeStoredImage puts a config.json where Tart keeps the one of an image.
// A tag in Tart's cache is a link to the directory of the digest it names, so
// linkFrom, when set, is created as a link to dir.
func writeStoredImage(t *testing.T, home, dir, linkFrom, config string) {
	t.Helper()
	full := filepath.Join(home, filepath.FromSlash(dir))
	if err := os.MkdirAll(full, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(full, "config.json"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	if linkFrom != "" {
		if err := os.Symlink(full, filepath.Join(home, filepath.FromSlash(linkFrom))); err != nil {
			t.Fatal(err)
		}
	}
}

// Tart keeps the config.json of every image it has: a local VM under vms/,
// a pulled image under cache/OCIs/. The guest OS is one field of that file,
// so reading it must not cost a clone, which takes Tart's global lock, can
// pull a whole image, and is refused below the clone floor.
func TestDetectTartGuest_ReadsStoredConfigWithoutCloning(t *testing.T) {
	const digest = "sha256:0123456789abcdef"
	for _, tc := range []struct {
		name     string
		image    string
		dir      string // where the image's files are, under TART_HOME
		linkFrom string
	}{
		{name: "local VM", image: "linux-base", dir: "vms/linux-base"},
		{name: "tag", image: "ghcr.io/org/linux:24.04", dir: "cache/OCIs/ghcr.io/org/linux/" + digest, linkFrom: "cache/OCIs/ghcr.io/org/linux/24.04"},
		{name: "no tag means latest", image: "ghcr.io/org/linux", dir: "cache/OCIs/ghcr.io/org/linux/" + digest, linkFrom: "cache/OCIs/ghcr.io/org/linux/latest"},
		{name: "digest", image: "ghcr.io/org/linux@" + digest, dir: "cache/OCIs/ghcr.io/org/linux/" + digest},
		{name: "nested namespace", image: "ghcr.io/org/team/linux:1", dir: "cache/OCIs/ghcr.io/org/team/linux/1"},
		{name: "registry with a port", image: "localhost:5000/linux:1", dir: "cache/OCIs/localhost%3A5000/linux/1"},
		{name: "registry with a port and no tag", image: "localhost:5000/org/linux", dir: "cache/OCIs/localhost%3A5000/org/linux/latest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			writeStoredImage(t, home, tc.dir, tc.linkFrom, `{"os":"linux"}`)
			// A clone would report macOS, so only the stored file says linux.
			r := &cloningRunner{home: home, config: `{"os":"darwin"}`}

			guest, err := DetectTartGuest(context.Background(), r, home, tc.image, CloneFloor{MinFreeBytes: 1, FreeBytes: func(string) (uint64, error) { return 0, nil }})
			if err != nil {
				t.Fatalf("DetectTartGuest() error: %v", err)
			}
			if guest != TartGuestLinux {
				t.Fatalf("guest = %v, want linux from the stored config", guest)
			}
			if len(r.calls) != 0 {
				t.Fatalf("detection ran %v, want no tart command", r.calls)
			}
		})
	}
}

// Anything the stored file cannot answer falls back to the clone, which is
// what detection did before and still reports a proper error.
func TestDetectTartGuest_ClonesWhenStoredConfigCannotAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		image  string
		stored string // config.json content at storedAt; "" writes nothing
		at     string
	}{
		{name: "image not stored", image: "ghcr.io/org/linux:1"},
		{name: "stored config is not JSON", image: "linux-base", stored: "not json", at: "vms/linux-base"},
		{name: "stored config names an unknown OS", image: "linux-base", stored: `{"os":"plan9"}`, at: "vms/linux-base"},
		// The two names below would resolve to the stored config given for
		// them if their odd parts were joined into a path as they are. That
		// file says macOS, so only a refusal to place the name reaches the
		// clone, which says linux.
		{name: "name with a part that climbs out of its directory", image: "ghcr.io/../other/linux:1", stored: `{"os":"darwin"}`, at: "cache/OCIs/other/linux/1"},
		{name: "name with an empty part", image: "ghcr.io//linux:1", stored: `{"os":"darwin"}`, at: "cache/OCIs/ghcr.io/linux/1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if tc.stored != "" {
				writeStoredImage(t, home, tc.at, "", tc.stored)
			}
			r := &cloningRunner{home: home, config: `{"os":"linux"}`}

			guest, err := DetectTartGuest(context.Background(), r, home, tc.image, CloneFloor{})
			if err != nil || guest != TartGuestLinux {
				t.Fatalf("DetectTartGuest() = %v, %v; want linux from the clone", guest, err)
			}
			if len(r.calls) == 0 || r.calls[0].args[0] != "clone" || r.calls[0].args[1] != tc.image {
				t.Fatalf("detection did not fall back to a clone of the image: %v", r.calls)
			}
		})
	}
}
