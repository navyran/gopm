package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/navyran/gopm/internal/guardian"
)

func updateTestRelease(tag, platform, extension string) githubRelease {
	archive := "gopm_" + strings.TrimPrefix(tag, "v") + "_" + platform + extension
	base := updateRepo + "/download/" + tag + "/"
	return githubRelease{Tag: tag, Prerelease: strings.Contains(tag, "-"), Assets: []releaseAsset{
		{Name: archive, URL: base + archive, Size: 1},
		{Name: checksumAssetName, URL: base + checksumAssetName, Size: 1},
	}}
}

func TestUpdateReleaseSelection(t *testing.T) {
	const platform = "linux_armv7"
	stable := updateTestRelease("v2.0.0", platform, ".tar.gz")
	rc1 := updateTestRelease("v2.0.0-rc1", platform, ".tar.gz")
	rc2 := updateTestRelease("v2.0.0-rc2", platform, ".tar.gz")
	futureRC := updateTestRelease("v2.1.0-rc1", platform, ".tar.gz")
	futureRC.Prerelease = false // 正式通道也必须识别标签本身的预发布版本。
	draft := updateTestRelease("v3.0.0", platform, ".tar.gz")
	draft.Draft = true
	armV6 := updateTestRelease("v2.1.0", "linux_armv6", ".tar.gz")
	missingChecksum := updateTestRelease("v2.2.0", platform, ".tar.gz")
	missingChecksum.Assets = missingChecksum.Assets[:1]
	invalidChecksum := updateTestRelease("v2.3.0", platform, ".tar.gz")
	invalidChecksum.Assets[1].URL = "https://example.invalid/" + checksumAssetName
	legacyRC := updateTestRelease("v0.2.0-rc.1", platform, ".tar.gz")

	for _, test := range []struct {
		name, current, channel, platform string
		releases                         []githubRelease
		status, latest, asset            string
	}{
		{"候选版排序", rc1.Tag, "dev", platform, []githubRelease{rc2, rc1}, "available", rc2.Tag, rc2.Assets[0].Name},
		{"正式版优先于同版本候选版", rc1.Tag, "dev", platform, []githubRelease{stable, rc2}, "available", stable.Tag, stable.Assets[0].Name},
		{"正式通道排除候选版和草稿", "1.9.0", "stable", platform, []githubRelease{futureRC, stable, draft}, "available", stable.Tag, stable.Assets[0].Name},
		{"不会降级", "v2.1.0", "stable", platform, []githubRelease{stable}, "up_to_date", stable.Tag, ""},
		{"相同版本无需更新", stable.Tag, "stable", platform, []githubRelease{stable}, "up_to_date", stable.Tag, ""},
		{"未知构建仍显示发布信息", "master", "stable", platform, []githubRelease{stable}, "unknown_version", stable.Tag, stable.Assets[0].Name},
		{"没有正式发布", "v1.9.0", "stable", platform, []githubRelease{rc1, draft}, "no_release", "", ""},
		{"旧 RC 不兼容 guardian", "master", "dev", platform, []githubRelease{legacyRC}, "incompatible_release", legacyRC.Tag, ""},
		{"ARMv6 不可用于 ARMv7", "v1.9.0", "stable", platform, []githubRelease{armV6}, "no_package", armV6.Tag, ""},
		{"选择匹配的 ARMv6 构建", "v1.9.0", "stable", "linux_armv6", []githubRelease{stable, armV6}, "available", armV6.Tag, armV6.Assets[0].Name},
		{"缺少校验文件", "v1.9.0", "stable", platform, []githubRelease{missingChecksum}, "no_package", missingChecksum.Tag, ""},
		{"回退到较早的兼容版本", "v1.9.0", "stable", platform, []githubRelease{stable, missingChecksum, armV6, invalidChecksum}, "available", stable.Tag, stable.Assets[0].Name},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := findUpdate(test.releases, test.current, test.channel, test.platform)
			if got.Status != test.status || got.LatestVersion != test.latest || got.Asset != test.asset {
				t.Fatalf("得到 %s / %s / %s，期望 %s / %s / %s", got.Status, got.LatestVersion, got.Asset, test.status, test.latest, test.asset)
			}
		})
	}
	if got := defaultUpdateChannel(rc1.Tag); got != "dev" {
		t.Errorf("候选版默认通道 = %q，期望 dev", got)
	}
	if got := defaultUpdateChannel(stable.Tag); got != "stable" {
		t.Errorf("正式版默认通道 = %q，期望 stable", got)
	}
}

type updateTestTransport func(*http.Request) (*http.Response, error)

func (f updateTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestUpdateDownloadFallbackAndCredentialScope(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "fixture-update-token")
	asset := updateTestRelease("v2.0.0", updatePlatform(), ".tar.gz").Assets[0]
	asset.ID = 42
	const contents = "archive fixture contents"
	asset.Size = int64(len(contents))
	var hosts []string
	client := newUpdateClient()
	client.Transport = updateTestTransport(func(req *http.Request) (*http.Response, error) {
		hosts = append(hosts, req.URL.Host)
		response := &http.Response{Header: make(http.Header), Body: http.NoBody}
		switch req.URL.Host {
		case "github.com":
			if req.Header.Get("Authorization") != "" {
				t.Error("公开下载 URL 收到了 API 凭据")
			}
			response.StatusCode = http.StatusServiceUnavailable
		case "api.github.com":
			if req.URL.Path != updateAssetPath+"42" || req.Header.Get("Accept") != "application/octet-stream" || req.Header.Get("Authorization") != "Bearer fixture-update-token" {
				t.Error("官方资产 API 请求不正确")
			}
			response.StatusCode = http.StatusFound
			response.Header.Set("Location", "https://release-assets.githubusercontent.com/asset")
		case "release-assets.githubusercontent.com":
			if req.Header.Get("Authorization") != "" {
				t.Error("资源 CDN 收到了 API 凭据")
			}
			response.StatusCode = http.StatusOK
			response.Body = io.NopCloser(strings.NewReader(contents))
		default:
			return nil, fmt.Errorf("收到意外的下载请求 %s", req.URL.Host)
		}
		return response, nil
	})
	var destination bytes.Buffer
	if _, err := downloadReleaseAsset(t.Context(), client, asset, &destination); err != nil || destination.String() != contents {
		t.Fatalf("备用下载失败：%v", err)
	}
	if strings.Join(hosts, ",") != "github.com,api.github.com,release-assets.githubusercontent.com" {
		t.Fatalf("下载顺序不正确：%v", hosts)
	}
}

func TestUpdateAPIPermissionsAndFailureCache(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")
	stable := updateTestRelease("v2.0.0", updatePlatform(), ".tar.gz")
	rc := updateTestRelease("v2.1.0-rc1", updatePlatform(), ".tar.gz")
	var calls int
	client := &http.Client{Transport: updateTestTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		page := "1"
		if calls == 3 {
			page = "2"
		}
		if req.Method != http.MethodGet || req.URL.String() != updateAPI+"?per_page=100&page="+page || calls > 3 {
			return nil, fmt.Errorf("收到意外的上游请求 %s %s（第 %d 次）", req.Method, req.URL, calls)
		}
		if calls == 1 {
			return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader("上游响应详情"))}, nil
		}
		batch, header := stable, make(http.Header)
		if page == "1" {
			batch = rc
			header.Set("Link", "<"+updateAPI+"?per_page=100&page=2>; rel=\"next\"")
		}
		body, err := json.Marshal([]githubRelease{batch})
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}
	checker := &updateChecker{query: func(ctx context.Context) ([]githubRelease, error) {
		return queryUpdateReleases(ctx, client)
	}}
	handler := http.HandlerFunc(checker.serveHTTP)
	admin := controlPrincipal{Admin: true, Kind: "session"}
	const endpoint = "/api/v1/update?channel=stable"
	for _, principal := range []controlPrincipal{{}, {Kind: "session"}, {Admin: true, Kind: "key"}} {
		appFixtureRequest(t, handler, principal, http.MethodGet, endpoint, "", "", http.StatusForbidden)
	}
	appFixtureRequest(t, handler, admin, http.MethodGet, "/api/v1/update?channel=invalid", "", "", http.StatusBadRequest)
	if calls != 0 {
		t.Fatalf("无权限或通道无效的请求触发了 %d 次上游查询", calls)
	}

	for _, path := range []string{endpoint, endpoint + "&refresh=1"} {
		res := appFixtureRequest(t, handler, admin, http.MethodGet, path, "", "", http.StatusBadGateway)
		if strings.Contains(res.Body.String(), "上游响应详情") {
			t.Fatalf("接口泄露上游响应详情：%s", res.Body)
		}
	}
	if calls != 1 {
		t.Fatalf("缓存期内上游查询次数 = %d，期望 1", calls)
	}

	checker.mu.Lock()
	checker.checkedAt = time.Now().Add(-31 * time.Second)
	checker.mu.Unlock()
	res := appFixtureRequest(t, handler, admin, http.MethodGet, endpoint, "", "", http.StatusOK)
	result := appFixtureDecode[updateResult](t, res)
	if result.Channel != "stable" || result.CurrentVersion != version || result.LatestVersion != stable.Tag {
		t.Fatalf("上游恢复后的检查结果异常：%+v", result)
	}
	local := controlPrincipal{Admin: true, Kind: "local"}
	res = appFixtureRequest(t, handler, local, http.MethodGet, "/api/v1/update?channel=dev&refresh=1", "", "", http.StatusOK)
	result = appFixtureDecode[updateResult](t, res)
	if result.Channel != "dev" || result.LatestVersion != rc.Tag || calls != 3 {
		t.Fatalf("未使用缓存的两页发布数据：结果 %+v，上游查询 %d 次", result, calls)
	}
}

const (
	updateTestOldBinary = "原有的可执行文件"
	updateTestNewBinary = "更新后的可执行文件"
)

func updateTestTarget(t *testing.T) (config, target string, original os.FileInfo) {
	t.Helper()
	dir := t.TempDir()
	config = filepath.Join(dir, "config.yml")
	executable := "gopm"
	if runtime.GOOS == "windows" {
		executable += ".exe"
	}
	target = filepath.Join(dir, executable)
	if err := os.WriteFile(config, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(updateTestOldBinary), 0750); err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	return config, target, original
}

func updateTestArchive(t *testing.T, extension, content string, names ...string) []byte {
	t.Helper()
	var data bytes.Buffer
	if extension == ".zip" {
		archive := zip.NewWriter(&data)
		for _, name := range names {
			entry, err := archive.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(entry, content); err != nil {
				t.Fatal(err)
			}
		}
		if err := archive.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		compressed := gzip.NewWriter(&data)
		archive := tar.NewWriter(compressed)
		for _, name := range names {
			if err := archive.WriteHeader(&tar.Header{Name: name, Mode: 0755, Size: int64(len(content))}); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(archive, content); err != nil {
				t.Fatal(err)
			}
		}
		if err := archive.Close(); err != nil {
			t.Fatal(err)
		}
		if err := compressed.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return data.Bytes()
}

func updateTestFile(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("读取 %s：得到 %q，期望 %q，错误 %v", path, data, want, err)
	}
}

func TestUpdateInstallAndArchiveValidation(t *testing.T) {
	for _, test := range []struct {
		name, extension, wantError string
		pathEscape, duplicate      bool
	}{
		{name: "从 tar.gz 安装并备份", extension: ".tar.gz"},
		{name: "从 ZIP 安装并备份", extension: ".zip"},
		{name: "校验文件不匹配时保留旧文件", extension: ".tar.gz", wantError: "SHA-256 checksum mismatch"},
		{name: "GitHub 摘要不匹配时保留旧文件", extension: ".zip", wantError: "GitHub's SHA-256 digest"},
		{name: "重复的可执行文件被拒绝", extension: ".tar.gz", duplicate: true, wantError: "duplicate gopm executable"},
		{name: "ZIP 中的越界路径被拒绝", extension: ".zip", pathEscape: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, target, original := updateTestTarget(t)
			executable := filepath.Base(target)
			names := []string{"./" + executable}
			if test.duplicate {
				names = append(names, executable)
			}
			if test.pathEscape {
				names = []string{"../" + executable}
			}
			archive := updateTestArchive(t, test.extension, updateTestNewBinary, names...)
			assetDigest := sha256.Sum256(archive)
			listedDigest := assetDigest
			switch test.wantError {
			case "SHA-256 checksum mismatch":
				listedDigest[0] ^= 1
			case "GitHub's SHA-256 digest":
				assetDigest[0] ^= 1
			}
			platform := updatePlatform()
			release := updateTestRelease("v2.0.0", platform, test.extension)
			manifest := fmt.Appendf(nil, "%x *%s\n", listedDigest, release.Assets[0].Name)
			release.Assets[0].Size = int64(len(archive))
			release.Assets[0].Digest = fmt.Sprintf("sha256:%x", assetDigest)
			release.Assets[1].Size = int64(len(manifest))
			result := findUpdate([]githubRelease{release}, "v1.0.0", "stable", platform)
			if result.Status != "available" {
				t.Fatalf("安装用资产选择失败：%+v", result)
			}
			var downloads []string
			assets := map[string][]byte{release.Assets[0].URL: archive, release.Assets[1].URL: manifest}
			client := &http.Client{Transport: updateTestTransport(func(req *http.Request) (*http.Response, error) {
				data, ok := assets[req.URL.String()]
				if req.Method != http.MethodGet || !ok {
					return nil, fmt.Errorf("收到意外的资产请求 %s %s", req.Method, req.URL)
				}
				downloads = append(downloads, req.URL.String())
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, nil
			})}
			backup, err := installUpdate(t.Context(), client, result, config, target, original, func(context.Context, string, string) error { return nil })
			if len(downloads) != 2 || downloads[0] != release.Assets[1].URL || downloads[1] != release.Assets[0].URL {
				t.Fatalf("应先下载校验文件再下载归档：请求 %v，安装错误 %v", downloads, err)
			}
			if test.wantError != "" || test.pathEscape {
				if err == nil || (test.wantError != "" && !strings.Contains(err.Error(), test.wantError)) || backup != "" {
					t.Fatalf("更新应在替换前失败：备份 %q，错误 %v", backup, err)
				}
				updateTestFile(t, target, updateTestOldBinary)
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if filepath.Dir(filepath.Dir(backup)) != filepath.Dir(target) || filepath.Base(backup) != executable {
					t.Fatalf("备份未保存在可执行文件所在目录下：%q", backup)
				}
				updateTestFile(t, target, updateTestNewBinary)
				updateTestFile(t, backup, updateTestOldBinary)
				info, err := os.Stat(target)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != original.Mode().Perm() {
					t.Errorf("更新后权限 = %v，期望 %v", info.Mode().Perm(), original.Mode().Perm())
				}
			}
			for _, pattern := range []string{".gopm-update-*", ".gopm-backup-*"} {
				matches, err := filepath.Glob(filepath.Join(filepath.Dir(target), pattern))
				wantCount := 0
				if pattern == ".gopm-backup-*" && backup != "" {
					wantCount = 1
				}
				if err != nil || len(matches) != wantCount {
					t.Errorf("%s 匹配到 %v，期望 %d 项，错误 %v", pattern, matches, wantCount, err)
				}
			}
		})
	}
}

func TestUpdateInstallRunsCompatibleProductBinary(t *testing.T) {
	config, target, original := updateTestTarget(t)
	const nextVersion = "0.2.1"
	product := filepath.Join(t.TempDir(), filepath.Base(target))
	build := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-ldflags", "-X main.version="+nextVersion, "-o", product, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("编译更新测试二进制：%v\n%s", err, output)
	}
	payload, err := os.ReadFile(product)
	if err != nil {
		t.Fatal(err)
	}
	archive := updateTestArchive(t, ".tar.gz", string(payload), filepath.Base(target))
	platform := updatePlatform()
	release := updateTestRelease("v"+nextVersion, platform, ".tar.gz")
	checksum := fmt.Appendf(nil, "%x  %s\n", sha256.Sum256(archive), release.Assets[0].Name)
	release.Assets[0].Size = int64(len(archive))
	release.Assets[1].Size = int64(len(checksum))
	result := findUpdate([]githubRelease{release}, "0.2.0", "stable", platform)
	assets := map[string][]byte{release.Assets[0].URL: archive, release.Assets[1].URL: checksum}
	client := &http.Client{Transport: updateTestTransport(func(req *http.Request) (*http.Response, error) {
		data, ok := assets[req.URL.String()]
		if !ok {
			return nil, fmt.Errorf("收到意外的测试资产请求")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})}
	wrongVersion := result
	wrongVersion.LatestVersion = "v0.2.2"
	if backup, err := installUpdate(t.Context(), client, wrongVersion, config, target, original, verifyUpdateVersion); err == nil || !strings.Contains(err.Error(), "expected version") || backup != "" {
		t.Fatalf("不匹配的版本应在替换前拒绝，备份 %q，错误 %v", backup, err)
	}
	updateTestFile(t, target, updateTestOldBinary)
	backup, err := installUpdate(t.Context(), client, result, config, target, original, verifyUpdateVersion)
	if err != nil {
		t.Fatal(err)
	}
	updateTestFile(t, backup, updateTestOldBinary)
	if err := verifyUpdateVersion(t.Context(), target, result.LatestVersion); err != nil {
		t.Fatalf("新版应从原有路径启动并报告正确版本：%v", err)
	}
}

func TestUpdateReplacementRestoresOriginalOnFailure(t *testing.T) {
	_, target, _ := updateTestTarget(t)
	backup, err := backupAndReplace(target, filepath.Join(filepath.Dir(target), "missing-candidate"))
	if err == nil || backup != "" {
		t.Fatalf("失败后应恢复原可执行文件，备份 %q，错误 %v", backup, err)
	}
	updateTestFile(t, target, updateTestOldBinary)
}

func TestUpdateInstallChecksLocksBeforeDownload(t *testing.T) {
	config, target, original := updateTestTarget(t)
	var downloads int
	client := &http.Client{Transport: updateTestTransport(func(req *http.Request) (*http.Response, error) {
		downloads++
		return nil, fmt.Errorf("锁被占用时收到下载请求 %s", req.URL)
	})}
	platform := updatePlatform()
	result := findUpdate([]githubRelease{updateTestRelease("v2.0.0", platform, ".tar.gz")}, "v1.0.0", "stable", platform)
	for _, test := range []struct {
		name string
		hold func(func() error) error
	}{
		{"旧版实例的配置锁", func(run func() error) error { return guardian.WithOfflineInstance(config, run) }},
		{"可执行文件锁", func(run func() error) error { return guardian.WithOfflineExecutable(target, original, run) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := test.hold(func() error {
				backup, err := installUpdate(t.Context(), client, result, config, target, original, func(context.Context, string, string) error { return nil })
				if err == nil || backup != "" || downloads != 0 {
					t.Errorf("占用锁时应在开始下载前拒绝：备份 %q，错误 %v，下载 %d 次", backup, err, downloads)
				}
				return nil
			}); err != nil {
				t.Fatalf("获取测试锁失败：%v", err)
			}
			updateTestFile(t, target, updateTestOldBinary)
		})
	}
}
