package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// TartGuest is the guest operating system of a Tart image. The zero value is
// macOS, so an unknown guest is always held to Apple's limit.
type TartGuest int

const (
	TartGuestMacOS TartGuest = iota
	TartGuestLinux
)

// String returns "macos" or "linux".
func (g TartGuest) String() string {
	if g == TartGuestLinux {
		return "linux"
	}
	return "macos"
}

// DetectTartGuest reads the guest OS of image from the config.json Tart
// already keeps for it, which costs nothing. Only when that file cannot
// answer (the image is not stored yet, or Tart stores it somewhere this code
// does not know) does it read the config of a temporary clone instead. That
// clone passes floor like every other clone (CloneTartVM).
func DetectTartGuest(ctx context.Context, runner CommandRunner, home, image string, floor CloneFloor) (TartGuest, error) {
	if guest, ok := tartGuestFromStore(home, image); ok {
		return guest, nil
	}
	release, err := AcquireTartInspectionLock(ctx, home)
	if err != nil {
		return TartGuestMacOS, err
	}
	defer release()
	name := KeepVMName()
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, _ = runner.Run(cleanupCtx, "tart", "delete", name)
	}()
	// Tart may publish the clone before a later prune or cancellation fails.
	if err := CloneTartVM(ctx, runner, home, floor, image, name); err != nil {
		return TartGuestMacOS, fmt.Errorf("clone Tart image %q for guest detection: %w", image, err)
	}
	if err := ctx.Err(); err != nil {
		return TartGuestMacOS, err
	}
	cfg, err := readTartVMConfig(home, name)
	if err != nil {
		return TartGuestMacOS, fmt.Errorf("detect guest of Tart image %q: %w", image, err)
	}
	guest, err := tartGuestFromConfig(cfg)
	if err != nil {
		return TartGuestMacOS, fmt.Errorf("detect guest of Tart image %q: %w", image, err)
	}
	return guest, nil
}

// TartImagePresent reports whether Tart already has image locally.
func TartImagePresent(ctx context.Context, runner CommandRunner, image string) (bool, error) {
	out, err := runner.Run(ctx, "tart", "list", "--format", "json")
	if err != nil {
		return false, err
	}
	names, err := tartListNames(out)
	if err != nil {
		return false, err
	}
	return names[image], nil
}

// TartHomeDir resolves the directory tart keeps VMs under: home, then
// $TART_HOME, then ~/.tart.
func TartHomeDir(home string) (string, error) {
	if home != "" {
		return home, nil
	}
	if env := os.Getenv("TART_HOME"); env != "" {
		return env, nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home dir: %w", err)
	}
	return filepath.Join(userHome, ".tart"), nil
}

// tartGuestFromStore reads the guest OS of image from Tart's own storage. It
// reports false whenever that does not give a definite answer, and the
// caller then asks Tart for a clone.
func tartGuestFromStore(home, image string) (TartGuest, bool) {
	tartHome, err := TartHomeDir(home)
	if err != nil {
		return TartGuestMacOS, false
	}
	path, ok := tartStoredConfigPath(tartHome, image)
	if !ok {
		return TartGuestMacOS, false
	}
	cfg, err := readTartConfigFile(path)
	if err != nil {
		return TartGuestMacOS, false
	}
	guest, err := tartGuestFromConfig(cfg)
	return guest, err == nil
}

// tartStoredConfigPath returns where Tart keeps the config.json of image
// under tartHome. It reports false for a name it cannot place.
//
// Tart keeps a local VM in vms/<name> and a pulled image in
// cache/OCIs/<host>/<namespace>/<reference>. The host has its ":" written as
// "%3A". The reference is a tag, "latest" when the name has none, or a
// "sha256:" digest, and a tag is a link to the directory of the digest it
// names. A name with a "/" is a pulled image; a local VM name cannot have
// one. (VMStorageLocal, VMStorageOCI and RemoteName in Tart's source, read at
// 2.40.1 and unchanged on its main branch in December 2026.)
func tartStoredConfigPath(tartHome, image string) (string, bool) {
	host, rest, pulled := strings.Cut(image, "/")
	if !pulled {
		if !plainPathPart(image) {
			return "", false
		}
		return filepath.Join(tartHome, "vms", image, "config.json"), true
	}
	namespace, reference := rest, "latest"
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		namespace, reference = rest[:at], rest[at+1:]
		if !strings.HasPrefix(reference, "sha256:") {
			return "", false
		}
	} else if colon := strings.LastIndex(rest, ":"); colon > strings.LastIndex(rest, "/") {
		namespace, reference = rest[:colon], rest[colon+1:]
	}
	parts := []string{tartHome, "cache", "OCIs", strings.ReplaceAll(host, ":", "%3A")}
	parts = append(parts, strings.Split(namespace, "/")...)
	parts = append(parts, reference, "config.json")
	for _, part := range parts[3:] {
		if !plainPathPart(part) {
			return "", false
		}
	}
	return filepath.Join(parts...), true
}

// plainPathPart reports whether s is one ordinary path element, so a name
// built from it cannot point outside the directory it is joined to.
func plainPathPart(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\\x00")
}

// readTartVMConfig decodes the config.json of the local VM name. home is
// resolved as in TartHomeDir.
func readTartVMConfig(home, name string) (map[string]any, error) {
	tartHome, err := TartHomeDir(home)
	if err != nil {
		return nil, err
	}
	return readTartConfigFile(filepath.Join(tartHome, "vms", name, "config.json"))
}

// readTartConfigFile decodes one config.json written by Tart.
func readTartConfigFile(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read VM config: %w", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse VM config: %w", err)
	}
	if cfg == nil {
		return nil, fmt.Errorf("parse VM config: expected an object")
	}
	return cfg, nil
}

// tartGuestFromConfig reads the guest OS from a VM's decoded config.json.
// Tart writes "os" as "darwin" or "linux" and decodes a config without the
// key as darwin, so a missing key is macOS. Any other value is an error.
func tartGuestFromConfig(cfg map[string]any) (TartGuest, error) {
	value, ok := cfg["os"]
	if !ok {
		return TartGuestMacOS, nil
	}
	name, ok := value.(string)
	if !ok {
		return TartGuestMacOS, fmt.Errorf(`VM config "os" is not a string: %v`, value)
	}
	switch name {
	case "darwin":
		return TartGuestMacOS, nil
	case "linux":
		return TartGuestLinux, nil
	default:
		return TartGuestMacOS, fmt.Errorf("unknown guest OS %q in VM config", name)
	}
}
