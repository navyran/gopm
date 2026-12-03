package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/navyran/gopm/internal/guardian"
)

const maxUpdateExecutable = 128 << 20

func openReleaseAsset(ctx context.Context, client *http.Client, asset releaseAsset, useAPI bool) (*http.Response, error) {
	assetURL := asset.URL
	if useAPI {
		assetURL = fmt.Sprintf("https://api.github.com%s%d", updateAssetPath, asset.ID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, assetURL, nil)
	if err != nil {
		return nil, errors.New("invalid release asset URL")
	}
	if useAPI {
		req.Header.Set("Accept", "application/octet-stream")
		setUpdateAPIAuth(req)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("could not download GitHub release asset")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GitHub asset download returned HTTP %d", resp.StatusCode)
	}
	if useAPI && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		resp.Body.Close()
		return nil, errors.New("GitHub returned asset metadata instead of a download")
	}
	return resp, nil
}

func downloadReleaseAsset(ctx context.Context, client *http.Client, asset releaseAsset, dst io.Writer) ([]byte, error) {
	resp, err := openReleaseAsset(ctx, client, asset, false)
	if err != nil && asset.ID > 0 && ctx.Err() == nil {
		resp, err = openReleaseAsset(ctx, client, asset, true)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", asset.Name, err)
	}
	defer resp.Body.Close()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(resp.Body, asset.Size+1))
	if err != nil || n != asset.Size {
		return nil, errors.New("release asset download incomplete or size mismatched")
	}
	actual := hash.Sum(nil)
	if asset.Digest != "" {
		expected, err := assetDigest(asset)
		if err != nil || !bytes.Equal(actual, expected) {
			return nil, errors.New("release asset does not match GitHub's SHA-256 digest")
		}
	}
	return actual, nil
}

func releaseChecksum(contents, asset string) ([]byte, error) {
	var expected []byte
	for _, line := range strings.Split(contents, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != asset {
			continue
		}
		digest, err := hex.DecodeString(fields[0])
		if err != nil || len(digest) != sha256.Size || expected != nil {
			return nil, errors.New("invalid or duplicate SHA-256 checksum for the release package")
		}
		expected = digest
	}
	if expected == nil {
		return nil, errors.New("release package is missing from the SHA-256 checksum file")
	}
	return expected, nil
}

func extractUpdateZIP(dst io.Writer, source *os.File, size int64, executable string) error {
	archive, err := zip.NewReader(source, size)
	if err != nil {
		return err
	}
	var binary *zip.File
	for _, file := range archive.File {
		if file.Name != executable && file.Name != "./"+executable {
			continue
		}
		if binary != nil || !file.Mode().IsRegular() || file.UncompressedSize64 == 0 || file.UncompressedSize64 > maxUpdateExecutable {
			return errors.New("invalid or duplicate gopm executable in release package")
		}
		binary = file
	}
	if binary == nil {
		return errors.New("release package does not contain the gopm executable")
	}
	r, err := binary.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	n, err := io.Copy(dst, io.LimitReader(r, int64(binary.UncompressedSize64)+1))
	if err != nil || n != int64(binary.UncompressedSize64) {
		return errors.New("invalid gopm executable in ZIP package")
	}
	return nil
}

func extractUpdateTar(dst io.Writer, source *os.File, executable string) error {
	gzipReader, err := gzip.NewReader(source)
	if err != nil {
		return err
	}
	defer gzipReader.Close()
	bounded := &io.LimitedReader{R: gzipReader, N: maxUpdateExecutable + (8 << 20)}
	archive := tar.NewReader(bounded)
	found := false
	for {
		entry, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if entry.Name != executable && entry.Name != "./"+executable {
			continue
		}
		if found || entry.Typeflag != tar.TypeReg || entry.Size <= 0 || entry.Size > maxUpdateExecutable {
			return errors.New("invalid or duplicate gopm executable in release package")
		}
		if n, err := io.Copy(dst, archive); err != nil || n != entry.Size {
			return errors.New("invalid gopm executable in tar package")
		}
		found = true
	}
	if !found {
		return errors.New("release package does not contain the gopm executable")
	}
	// Read through the gzip trailer and ensure the decompression limit wasn't reached.
	if _, err := io.Copy(io.Discard, bounded); err != nil || bounded.N == 0 {
		return errors.New("invalid gzip stream or decompressed release package is too large")
	}
	return nil
}

func prepareUpdate(ctx context.Context, client *http.Client, release updateResult, workDir string, mode os.FileMode) (string, error) {
	var checksums bytes.Buffer
	if _, err := downloadReleaseAsset(ctx, client, release.checksums, &checksums); err != nil {
		return "", err
	}
	expected, err := releaseChecksum(checksums.String(), release.archive.Name)
	if err != nil {
		return "", err
	}
	archive, err := os.Create(filepath.Join(workDir, "download"))
	if err != nil {
		return "", err
	}
	defer archive.Close()
	actual, err := downloadReleaseAsset(ctx, client, release.archive, archive)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(actual, expected) {
		return "", errors.New("release package SHA-256 checksum mismatch")
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	executable := "gopm"
	if runtime.GOOS == "windows" {
		executable += ".exe"
	}
	candidate := filepath.Join(workDir, executable)
	binary, err := os.OpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	switch {
	case strings.HasSuffix(release.archive.Name, ".zip"):
		err = extractUpdateZIP(binary, archive, release.archive.Size, executable)
	default:
		err = extractUpdateTar(binary, archive, executable)
	}
	if err == nil {
		err = binary.Chmod(mode.Perm())
	}
	if err == nil {
		err = binary.Sync()
	}
	return candidate, errors.Join(err, binary.Close())
}

func verifyUpdateVersion(ctx context.Context, candidate, tag string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, candidate, "--version")
	cmd.Dir = filepath.Dir(candidate)
	cmd.Env = []string{"GOPM_HOME_DIR=" + cmd.Dir}
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return errors.New("the release executable failed its version check")
	}
	reported, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "gopm version ")
	if !ok || updateVersion(reported) != updateVersion(tag) {
		return errors.New("the release executable does not report the expected version")
	}
	return nil
}

func installUpdate(ctx context.Context, client *http.Client, release updateResult, config, target string, original os.FileInfo, verify func(context.Context, string, string) error) (string, error) {
	// Check early so an online instance doesn't trigger a download. Check again
	// during replacement because the instance may start while we are downloading.
	if err := guardian.WithOfflineInstance(config, func() error {
		return guardian.WithOfflineExecutable(target, original, func() error { return nil })
	}); err != nil {
		return "", err
	}
	dir := filepath.Dir(target)
	workDir, err := os.MkdirTemp(dir, ".gopm-update-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(workDir)
	candidate, err := prepareUpdate(ctx, client, release, workDir, original.Mode())
	if err != nil {
		return "", err
	}
	if err := verify(ctx, candidate, release.LatestVersion); err != nil {
		return "", err
	}
	var backup string
	// Keep both file identities locked across publication of the new path.
	err = guardian.WithOfflineExecutable(candidate, nil, func() error {
		return guardian.WithOfflineInstance(config, func() error {
			return guardian.WithOfflineExecutable(target, original, func() error {
				backup, err = backupAndReplace(target, candidate)
				return err
			})
		})
	})
	return backup, err
}

func backupAndReplace(target, candidate string) (string, error) {
	backupDir, err := os.MkdirTemp(filepath.Dir(target), ".gopm-backup-")
	if err != nil {
		return "", err
	}
	backup := filepath.Join(backupDir, filepath.Base(target))
	if err := replaceUpdateExecutable(target, candidate, backup); err != nil {
		if os.Remove(backupDir) == nil {
			backup = ""
		}
		return backup, err
	}
	return backup, nil
}

func replaceUpdateExecutable(target, candidate, backup string) error {
	if runtime.GOOS != "windows" {
		// A hard link retains the original file and allows atomic replacement.
		if err := os.Link(target, backup); err != nil {
			return err
		}
		if err := os.Rename(candidate, target); err != nil {
			return errors.Join(err, os.Remove(backup))
		}
		return nil
	}

	// A loaded Windows executable cannot be overwritten. Move it out of the
	// way first, and restore it if publishing the replacement fails.
	if err := os.Rename(target, backup); err != nil {
		return err
	}
	if err := os.Rename(candidate, target); err != nil {
		return errors.Join(err, os.Rename(backup, target))
	}
	return nil
}
