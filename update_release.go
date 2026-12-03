package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

const (
	updateAPI         = "https://api.github.com/repos/navyran/gopm/releases"
	updateAssetPath   = "/repos/navyran/gopm/releases/assets/"
	updateRepo        = "https://github.com/navyran/gopm/releases"
	checksumAssetName = "gopm_checksums.txt"
	maxUpdateBytes    = 128 << 20
)

type releaseAsset struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

type githubRelease struct {
	Tag        string         `json:"tag_name"`
	Draft      bool           `json:"draft"`
	Prerelease bool           `json:"prerelease"`
	Assets     []releaseAsset `json:"assets"`
}

type updateResult struct {
	CurrentVersion string `json:"currentVersion"`
	Channel        string `json:"channel"`
	Status         string `json:"status"`
	LatestVersion  string `json:"latestVersion,omitempty"`
	ReleaseURL     string `json:"releaseURL,omitempty"`
	Asset          string `json:"asset,omitempty"`
	archive        releaseAsset
	checksums      releaseAsset
}

func updateVersion(value string) string {
	value = "v" + strings.TrimPrefix(value, "v")
	// x/mod accepts abbreviated versions internally; release tags must have all three components.
	core, _, _ := strings.Cut(value, "-")
	core, _, _ = strings.Cut(core, "+")
	if strings.Count(core, ".") != 2 || !semver.IsValid(value) {
		return ""
	}
	return value
}

func defaultUpdateChannel(current string) string {
	if semver.Prerelease(updateVersion(current)) != "" {
		return "dev"
	}
	return "stable"
}

func updatePlatform() string {
	arch := runtime.GOARCH
	if arch == "arm" {
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, setting := range info.Settings {
				if setting.Key == "GOARM" {
					arm, _, _ := strings.Cut(setting.Value, ",")
					arch += "v" + arm
					break
				}
			}
		}
	}
	return runtime.GOOS + "_" + arch
}

func validReleaseAsset(tag string, asset releaseAsset, limit int64) bool {
	return asset.Size > 0 && asset.Size <= limit && asset.URL == updateRepo+"/download/"+url.PathEscape(tag)+"/"+url.PathEscape(asset.Name)
}

func findUpdate(releases []githubRelease, current, channel, platform string) updateResult {
	result := updateResult{CurrentVersion: current, Channel: channel, Status: "no_release"}
	installed := updateVersion(current)
	var latest, compatible, incompatible string
	for _, release := range releases {
		candidate := updateVersion(release.Tag)
		if release.Draft || candidate == "" || (channel == "stable" && (release.Prerelease || semver.Prerelease(candidate) != "")) {
			continue
		}
		if semver.Compare(candidate, updateVersion(latest)) > 0 {
			latest = release.Tag
		}
		if (installed != "" && semver.Compare(candidate, installed) <= 0) || semver.Compare(candidate, updateVersion(compatible)) <= 0 {
			continue
		}
		base := "gopm_" + strings.TrimPrefix(release.Tag, "v") + "_" + platform
		var archive, checksums releaseAsset
		for _, asset := range release.Assets {
			switch asset.Name {
			case checksumAssetName:
				if validReleaseAsset(release.Tag, asset, 1<<20) {
					checksums = asset
				}
			case base + ".tar.gz", base + ".zip":
				if validReleaseAsset(release.Tag, asset, maxUpdateBytes) && (archive.Name == "" || strings.HasSuffix(asset.Name, ".tar.gz")) {
					archive = asset
				}
			}
		}
		if archive.Name != "" && checksums.Name != "" {
			// This published RC predates guardian and ships an unversioned binary.
			if candidate == "v0.2.0-rc.1" {
				incompatible = release.Tag
				continue
			}
			compatible = release.Tag
			result.archive, result.checksums = archive, checksums
		}
	}
	result.LatestVersion = latest
	switch {
	case latest == "":
		return result
	case compatible != "":
		result.Status = "available"
		if installed == "" {
			result.Status = "unknown_version"
		}
		result.LatestVersion, result.Asset = compatible, result.archive.Name
	case installed != "" && semver.Compare(updateVersion(latest), installed) <= 0:
		result.Status = "up_to_date"
	case incompatible == latest:
		result.Status = "incompatible_release"
	default:
		result.Status = "no_package"
	}
	result.ReleaseURL = updateRepo + "/tag/" + url.PathEscape(result.LatestVersion)
	return result
}

func newUpdateClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 25 * time.Second
	return &http.Client{Transport: transport, Timeout: 3 * time.Minute, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		r.Header.Del("Authorization")
		if r.URL.Scheme == "https" && r.URL.User == nil && len(via) > 0 && len(via) < 5 {
			origin := via[0].URL
			if origin.Host == "github.com" || (origin.Host == "api.github.com" && strings.HasPrefix(origin.Path, updateAssetPath)) {
				switch r.URL.Host {
				case "github.com", "release-assets.githubusercontent.com", "objects.githubusercontent.com":
					return nil
				}
			}
		}
		return errors.New("unexpected GitHub redirect")
	}}
}

func setUpdateAPIAuth(req *http.Request) {
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

func queryUpdateReleases(ctx context.Context, client *http.Client) ([]githubRelease, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	var releases []githubRelease
	for page := 1; page <= 10; page++ {
		batch, next, err := queryReleasePage(ctx, client, page)
		if err != nil {
			return nil, err
		}
		releases = append(releases, batch...)
		if !next {
			return releases, nil
		}
	}
	return nil, errors.New("too many GitHub release pages")
}

func queryReleasePage(ctx context.Context, client *http.Client, page int) ([]githubRelease, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s?per_page=100&page=%d", updateAPI, page), nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	setUpdateAPIAuth(req)
	resp, err := client.Do(req)
	if err != nil {
		return nil, false, errors.New("could not reach GitHub Releases")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("GitHub Releases returned HTTP %d", resp.StatusCode)
	}
	const limit = 16 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	var batch []githubRelease
	if err != nil || len(body) > limit || json.Unmarshal(body, &batch) != nil || batch == nil {
		return nil, false, errors.New("invalid GitHub Releases response")
	}
	return batch, strings.Contains(resp.Header.Get("Link"), `rel="next"`), nil
}

func assetDigest(asset releaseAsset) ([]byte, error) {
	value, ok := strings.CutPrefix(asset.Digest, "sha256:")
	digest, err := hex.DecodeString(value)
	if !ok || err != nil || len(digest) != 32 {
		return nil, errors.New("invalid GitHub asset digest")
	}
	return digest, nil
}
