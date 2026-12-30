// Command release validates the artifact boundary shared with the updater.
package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"aead.dev/minisign"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/updater"
)

var targets = []struct{ os, arch string }{{"linux", "amd64"}, {"linux", "arm64"}, {"windows", "amd64"}, {"windows", "arm64"}}
var stable = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
var prerelease = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-rc\.[1-9][0-9]*$`)
var sha = regexp.MustCompile(`^[0-9a-f]{40}$`)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func identity() (updater.Identity, error) {
	id := updater.Identity{Version: os.Getenv("RELEASE_VERSION"), Commit: os.Getenv("RELEASE_COMMIT"), Channel: "main"}
	valid := false
	switch os.Getenv("RELEASE_MODE") {
	case "production":
		valid = stable.MatchString(id.Version)
	case "prerelease":
		id.Channel = "develop"
		valid = prerelease.MatchString(id.Version)
	case "fixture":
		valid = stable.MatchString(id.Version)
	}
	if !valid || !sha.MatchString(id.Commit) {
		return id, errors.New("invalid release mode, version, or full commit identity")
	}
	return id, nil
}

func windowsSigningRequired() (bool, error) {
	if os.Getenv("RELEASE_MODE") != "production" {
		return false, nil
	}
	switch os.Getenv("RELEASE_SIGN_WINDOWS") {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, errors.New("RELEASE_SIGN_WINDOWS must be 'true' or 'false' in production mode")
	}
}

func publicKey() (minisign.PublicKey, error) {
	var key minisign.PublicKey
	value := os.Getenv("MINISIGN_PUBLIC_KEY")
	if strings.ContainsAny(value, " \r\n\t") || key.UnmarshalText([]byte(value)) != nil {
		return key, errors.New("MINISIGN_PUBLIC_KEY must be the trusted Minisign base64 public-key line")
	}
	return key, nil
}

func installerName(version, arch string) string {
	return "anilist-arr-sync_" + version + "_windows_" + arch + "_setup.exe"
}

func expectedFiles(id updater.Identity, installers bool) []string {
	names := []string{"release.json"}
	for _, target := range targets {
		name, _ := updater.ArchiveName(id.Version, target.os, target.arch)
		names = append(names, name)
	}
	if installers {
		for _, arch := range []string{"amd64", "arm64"} {
			names = append(names, installerName(id.Version, arch))
		}
	}
	return names
}

func checksumEntries(data []byte) (map[string]string, error) {
	sums := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		parts := strings.Split(line, "  ")
		if len(parts) != 2 || len(parts[0]) != 64 || strings.ToLower(parts[0]) != parts[0] || filepath.Base(parts[1]) != parts[1] || strings.ContainsAny(parts[1], "\\/\r\n") {
			return nil, errors.New("invalid checksum line")
		}
		if _, err := hex.DecodeString(parts[0]); err != nil {
			return nil, errors.New("invalid SHA256")
		}
		if _, exists := sums[parts[1]]; exists {
			return nil, errors.New("duplicate checksum entry")
		}
		sums[parts[1]] = parts[0]
	}
	return sums, nil
}

func verifyFiles(dir string, id updater.Identity, installers bool) error {
	key, err := publicKey()
	if err != nil {
		return err
	}
	checksums, err := os.ReadFile(filepath.Join(dir, "checksums.txt"))
	if err != nil {
		return err
	}
	sig, err := os.ReadFile(filepath.Join(dir, "checksums.txt.minisig"))
	if err != nil || !minisign.Verify(key, checksums, sig) {
		return errors.New("missing or invalid checksum signature")
	}
	return verifyHashes(dir, id, installers, checksums)
}

func verifyHashes(dir string, id updater.Identity, installers bool, checksums []byte) error {
	sums, err := checksumEntries(checksums)
	if err != nil {
		return err
	}
	names := expectedFiles(id, installers)
	if len(names) != len(sums) {
		return errors.New("checksum coverage differs from required final artifacts")
	}
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		if fmt.Sprintf("%x", sha256.Sum256(data)) != sums[name] {
			return fmt.Errorf("final checksum mismatch: %s", name)
		}
	}
	return verifyManifest(dir, id)
}

func verifyManifest(dir string, id updater.Identity) error {
	data, err := os.ReadFile(filepath.Join(dir, "release.json"))
	if err != nil {
		return err
	}
	var actual updater.Identity
	if err := json.Unmarshal(data, &actual); err != nil || actual != id {
		return errors.New("signed release identity does not match expected source")
	}
	return nil
}

func verifyInstallerAuthenticode(dir string, id updater.Identity, signWindows bool) error {
	if !signWindows {
		return nil
	}
	if runtime.GOOS != "windows" {
		return errors.New("authenticode verification requires a Windows host")
	}
	for _, arch := range []string{"amd64", "arm64"} {
		command := exec.CommandContext(context.Background(), "pwsh", "-NoProfile", "-File", "packaging/verify-authenticode.ps1", "-Path", filepath.Join(dir, installerName(id.Version, arch)))
		if err := command.Run(); err != nil {
			return errors.New("final installer Authenticode verification failed")
		}
	}
	return nil
}

func verifyInstallerReceipts(dir string, id updater.Identity) error {
	for _, arch := range []string{"amd64", "arm64"} {
		receipt, err := os.ReadFile(filepath.Join(".release", "installer-verified-"+arch))
		if err != nil {
			return errors.New("both installer lifecycles must pass before signing checksums")
		}
		installer, err := os.ReadFile(filepath.Join(dir, installerName(id.Version, arch)))
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(receipt)) != fmt.Sprintf("%s %x", id.Commit, sha256.Sum256(installer)) {
			return errors.New("installer verification receipt does not cover final bytes and source commit")
		}
	}
	return nil
}

func writeChecksums(dir string, names []string) ([]byte, error) {
	sorted := slices.Clone(names)
	slices.Sort(sorted)
	var out strings.Builder
	for _, name := range sorted {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&out, "%x  %s\n", sha256.Sum256(data), name)
	}
	checksums := []byte(out.String())
	if err := os.WriteFile(filepath.Join(dir, "checksums.txt"), checksums, 0644); err != nil {
		return nil, err
	}
	return checksums, nil
}

func writeCleanOutputDir(destDir, srcDir string, names []string) error {
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return err
	}
	old, err := os.ReadDir(destDir)
	if err != nil {
		return err
	}
	for _, entry := range old {
		if !entry.Type().IsRegular() {
			return errors.New("unexpected entry in output directory")
		}
		if err := os.Remove(filepath.Join(destDir, entry.Name())); err != nil {
			return err
		}
	}
	for _, name := range names {
		b, err := os.ReadFile(filepath.Join(srcDir, name))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(destDir, name), b, 0644); err != nil {
			return err
		}
	}
	return nil
}

func signChecksums(checksumPath string, id updater.Identity, signWindows, requireInstallers bool) error {
	dir := filepath.Dir(checksumPath)
	checksums, err := os.ReadFile(checksumPath)
	if err != nil {
		return err
	}
	if err := verifyHashes(dir, id, true, checksums); err != nil {
		return err
	}
	if err := verifyBinaries(dir, id); err != nil {
		return err
	}
	if requireInstallers {
		if err := verifyInstallerAuthenticode(dir, id, signWindows); err != nil {
			return err
		}
		if err := verifyInstallerReceipts(dir, id); err != nil {
			return err
		}
	}
	private := []byte(os.Getenv("MINISIGN_PRIVATE_KEY"))
	password := os.Getenv("MINISIGN_PASSWORD")
	if len(private) == 0 || password == "" || !minisign.IsEncrypted(private) {
		return errors.New("password-protected MINISIGN_PRIVATE_KEY and MINISIGN_PASSWORD are required")
	}
	secret, err := minisign.DecryptKey(password, private)
	if err != nil {
		return errors.New("cannot decrypt configured Minisign key")
	}
	key, _ := publicKey()
	if !key.Equal(secret.Public()) {
		return errors.New("signing key does not match embedded verification key")
	}
	if err := os.WriteFile(checksumPath+".minisig", minisign.Sign(secret, checksums), 0644); err != nil {
		return err
	}
	return verifyFiles(dir, id, true)
}

func archiveBinary(path, platform string) ([]byte, error) {
	name := "anilist-arr-sync"
	if platform == "windows" {
		name += ".exe"
		z, err := zip.OpenReader(path)
		if err != nil {
			return nil, err
		}
		defer func() { _ = z.Close() }()
		if len(z.File) != 1 || z.File[0].Name != name || !z.File[0].Mode().IsRegular() {
			return nil, errors.New("portable ZIP must contain only the root executable")
		}
		r, err := z.File[0].Open()
		if err != nil {
			return nil, err
		}
		defer func() { _ = r.Close() }()
		return io.ReadAll(io.LimitReader(r, 256<<20))
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	h, err := tr.Next()
	if err != nil || h.Name != name || h.Typeflag != tar.TypeReg || h.Mode&0111 == 0 {
		return nil, errors.New("portable tar must contain the executable at its root")
	}
	data, err := io.ReadAll(io.LimitReader(tr, 256<<20))
	if err != nil {
		return nil, err
	}
	if _, err := tr.Next(); err != io.EOF {
		return nil, errors.New("unexpected portable tar entry")
	}
	return data, nil
}

func verifyBinaries(dir string, id updater.Identity) error {
	key := os.Getenv("MINISIGN_PUBLIC_KEY")
	signWindows, err := windowsSigningRequired()
	if err != nil {
		return err
	}
	for _, target := range targets {
		name, _ := updater.ArchiveName(id.Version, target.os, target.arch)
		data, err := archiveBinary(filepath.Join(dir, name), target.os)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		info, err := buildinfo.Read(bytes.NewReader(data))
		if err != nil {
			return err
		}
		settings := map[string]string{}
		for _, setting := range info.Settings {
			settings[setting.Key] = setting.Value
		}
		if settings["GOOS"] != target.os || settings["GOARCH"] != target.arch || settings["CGO_ENABLED"] != "0" {
			return fmt.Errorf("incorrect binary target: %s", name)
		}
		for _, input := range []string{"main.version=" + id.Version, "main.commit=" + id.Commit, "main.updatePublicKey=" + key, "main.date="} {
			if !strings.Contains(settings["-ldflags"], "-X "+input) {
				return fmt.Errorf("missing binary identity/trust input in %s", name)
			}
		}
		if target.os == "windows" && runtime.GOOS == "windows" && signWindows {
			if err := verifyAuthenticode(data); err != nil {
				return err
			}
		}
	}
	return nil
}

func verifyAuthenticode(data []byte) error {
	dir, err := os.MkdirTemp(".release", "verify-signature-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(filepath.Join(dir, "app.exe")); _ = os.Remove(dir) }()
	path := filepath.Join(dir, "app.exe")
	if err := os.WriteFile(path, data, 0600); err != nil {
		return err
	}
	return exec.CommandContext(context.Background(), "pwsh", "-NoProfile", "-File", "packaging/verify-authenticode.ps1", "-Path", path).Run()
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("expected prepare, stage, sign, finalize, verify, or export")
	}
	id, err := identity()
	if err != nil {
		return err
	}
	signWindows, err := windowsSigningRequired()
	if err != nil {
		return err
	}
	if _, err := publicKey(); err != nil {
		return err
	}
	switch args[0] {
	case "prepare":
		if _, err := os.Stat("web/dist/index.html"); err != nil {
			return errors.New("build the frontend before release compilation")
		}
		if os.Getenv("RELEASE_MODE") != "fixture" {
			head, err := exec.CommandContext(context.Background(), "git", "rev-parse", "HEAD").Output()
			if err != nil || strings.TrimSpace(string(head)) != id.Commit {
				return errors.New("release source commit does not match the embedded identity")
			}
			status, err := exec.CommandContext(context.Background(), "git", "status", "--porcelain", "--untracked-files=normal").Output()
			if err != nil || len(bytes.TrimSpace(status)) != 0 {
				return errors.New("release source must be a clean commit so the source offer matches the binaries")
			}
		}
		if err := os.MkdirAll(".release", 0755); err != nil {
			return err
		}
		stale, err := filepath.Glob(".release/*_setup.exe")
		if err != nil {
			return err
		}
		for _, path := range stale {
			if err := os.Remove(path); err != nil {
				return err
			}
		}
		for _, arch := range []string{"amd64", "arm64"} {
			if err := os.Remove(filepath.Join(".release", "installer-verified-"+arch)); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		b, err := json.Marshal(id)
		if err != nil {
			return err
		}
		return os.WriteFile(".release/release.json", append(b, '\n'), 0644)
	case "stage":
		if len(args) != 2 {
			return errors.New("expected stage <artifact directory>")
		}
		dir := args[1]
		if err := copyExtras(dir); err != nil {
			return err
		}
		if err := verifyManifest(dir, id); err != nil {
			return err
		}
		names := expectedFiles(id, true)
		for _, name := range names {
			if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
				return err
			}
		}
		if err := verifyBinaries(dir, id); err != nil {
			return err
		}
		if err := verifyInstallerAuthenticode(dir, id, signWindows); err != nil {
			return err
		}
		return writeCleanOutputDir(".release/staged", dir, names)
	case "sign":
		if len(args) != 2 {
			return errors.New("expected sign <checksums path>")
		}
		dir := filepath.Dir(args[1])
		if err := copyExtras(dir); err != nil {
			return err
		}
		requireInstallers := os.Getenv("RELEASE_MODE") == "production" || (os.Getenv("RELEASE_MODE") == "prerelease" && os.Getenv("RELEASE_INSTALL_TEST") == "1")
		return signChecksums(args[1], id, signWindows, requireInstallers)
	case "finalize":
		if len(args) != 2 {
			return errors.New("expected finalize <staged directory>")
		}
		dir := args[1]
		if err := verifyManifest(dir, id); err != nil {
			return err
		}
		names := expectedFiles(id, true)
		if _, err := writeChecksums(dir, names); err != nil {
			return err
		}
		requireInstallers := os.Getenv("RELEASE_MODE") == "production" || os.Getenv("RELEASE_MODE") == "prerelease" || os.Getenv("RELEASE_INSTALL_TEST") == "1"
		if err := signChecksums(filepath.Join(dir, "checksums.txt"), id, signWindows, requireInstallers); err != nil {
			return err
		}
		return writeCleanOutputDir(".release/final", dir, append(names, "checksums.txt", "checksums.txt.minisig"))
	case "verify", "export":
		if len(args) != 2 {
			return errors.New("expected verify/export <artifact directory>")
		}
		if err := verifyFiles(args[1], id, true); err != nil {
			return err
		}
		if err := verifyBinaries(args[1], id); err != nil {
			return err
		}
		if args[0] == "export" {
			return writeCleanOutputDir(".release/final", args[1], append(expectedFiles(id, true), "checksums.txt", "checksums.txt.minisig"))
		}
		return nil
	default:
		return errors.New("unknown release operation")
	}
}

func copyExtras(dir string) error {
	files, err := filepath.Glob(".release/*_setup.exe")
	if err != nil {
		return err
	}
	for _, path := range append(files, ".release/release.json") {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(path)), data, 0644); err != nil {
			return err
		}
	}
	return nil
}
