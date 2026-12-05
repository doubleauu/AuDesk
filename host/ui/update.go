package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	updateInstaller = "AuDesk-Host-Setup.exe"
	updateManifest  = "SHA256SUMS.txt"
	cnbRelease      = "https://cnb.cool/doubleauu/AuDesk/-/releases/"
	githubRelease   = "https://github.com/doubleauu/AuDesk/releases/"
	githubLatest    = "https://api.github.com/repos/doubleauu/AuDesk/releases/latest"
	updateDataLimit = 256 << 10
	updateFileLimit = 128 << 20
)

type HostUpdateInfo struct {
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version"`
	Source         string `json:"source"`
	Available      bool   `json:"available"`
}

type hostUpdate struct {
	info   HostUpdateInfo
	tag    string
	digest [sha256.Size]byte
}

type updateSource struct {
	name string
	base string
}

var (
	cnbUpdates    = updateSource{"CNB", cnbRelease}
	githubUpdates = updateSource{"GitHub", githubRelease}
	versionFormat = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$`)
	updateHTTP    = &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 4 || !isUpdateRedirect(via[0].URL, req.URL) {
				return errors.New("untrusted release redirect")
			}
			return nil
		},
	}
)

func isUpdateRedirect(from, to *url.URL) bool {
	if to.Scheme != "https" || to.User != nil || to.Port() != "" {
		return false
	}
	switch from.Hostname() {
	case "cnb.cool":
		return to.Hostname() == "asset.cnb.cool"
	case "github.com":
		return to.Hostname() == "release-assets.githubusercontent.com" || to.Hostname() == "objects.githubusercontent.com"
	default:
		return false
	}
}

func updateVersionTuple(version string) ([3]uint32, bool, error) {
	var numbers [3]uint32
	match := versionFormat.FindStringSubmatch(version)
	if match == nil {
		return numbers, false, errors.New("版本号格式无效")
	}
	for i, part := range match[1:4] {
		number, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return numbers, false, errors.New("版本号超出范围")
		}
		numbers[i] = uint32(number)
	}
	return numbers, match[4] == "", nil
}

func updateRequest(ctx context.Context, client *http.Client, address string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, errors.New("更新地址无效")
	}
	req.Header.Set("User-Agent", "AuDesk-Host-Updater")
	if address == githubLatest {
		req.Header.Set("Accept", "application/vnd.github+json")
	}
	resp, err := client.Do(req)
	if err != nil {
		// CDN redirects may contain transient signed URLs.
		return nil, errors.New("无法连接更新源或更新源重定向无效")
	}
	return resp, nil
}

func latestUpdateTag(ctx context.Context, client *http.Client, source updateSource) (string, error) {
	if source == cnbUpdates {
		// The public release page redirects to the exact tag without a CNB API token.
		noFollow := *client
		noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		resp, err := updateRequest(ctx, &noFollow, source.base+"latest")
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		tagURL, err := resp.Location()
		if resp.StatusCode < 300 || resp.StatusCode >= 400 || err != nil ||
			tagURL.Scheme != "https" || tagURL.Host != "cnb.cool" || tagURL.User != nil {
			return "", fmt.Errorf("无法确定 CNB 正式版本（HTTP %d）", resp.StatusCode)
		}
		tag, ok := strings.CutPrefix(tagURL.Path, "/doubleauu/AuDesk/-/releases/tag/")
		if !ok {
			return "", errors.New("CNB 正式版本地址无效")
		}
		return tag, nil
	}

	var release struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	data, err := readUpdateData(ctx, client, githubLatest)
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(data, &release); err != nil || release.Draft || release.Prerelease {
		return "", errors.New("GitHub 正式版本信息无效")
	}
	return release.Tag, nil
}

func readUpdateData(ctx context.Context, client *http.Client, address string) ([]byte, error) {
	resp, err := updateRequest(ctx, client, address)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("更新源返回 HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, updateDataLimit+1))
	if err != nil || len(data) > updateDataLimit {
		return nil, errors.New("无法读取完整的更新信息")
	}
	return data, nil
}

func installerDigest(data []byte) ([sha256.Size]byte, error) {
	var digest [sha256.Size]byte
	found := false
	for _, line := range strings.Split(string(data), "\n") {
		hash, file, ok := strings.Cut(strings.TrimSuffix(line, "\r"), " ")
		if !ok || strings.TrimPrefix(strings.TrimPrefix(file, " "), "*") != updateInstaller {
			continue
		}
		if found {
			return digest, errors.New("校验清单包含重复的 Windows 安装包")
		}
		if len(hash) != sha256.Size*2 {
			return digest, errors.New("安装包 SHA-256 格式无效")
		}
		if _, err := hex.Decode(digest[:], []byte(hash)); err != nil {
			return digest, errors.New("安装包 SHA-256 格式无效")
		}
		found = true
	}
	if !found {
		return digest, errors.New("校验清单没有 Windows 安装包")
	}
	return digest, nil
}

func findHostUpdate(ctx context.Context, client *http.Client, current string) (hostUpdate, error) {
	result := hostUpdate{info: HostUpdateInfo{CurrentVersion: current}}
	currentTuple, currentStable, err := updateVersionTuple(current)
	if err != nil {
		return result, err
	}
	var latestTuple [3]uint32
	var failures []error
	var incomplete bool
	for _, source := range []updateSource{cnbUpdates, githubUpdates} {
		sourceCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		tag, err := latestUpdateTag(sourceCtx, client, source)
		version, hasPrefix := strings.CutPrefix(tag, "v")
		tuple, stable, parseErr := updateVersionTuple(version)
		if err == nil && (!hasPrefix || parseErr != nil || !stable) {
			err = errors.New("正式版本号无效")
		}
		if err != nil {
			cancel()
			failures = append(failures, fmt.Errorf("%s：%w", source.name, err))
			continue
		}
		if versionOrder(tuple, currentTuple) > 0 || (tuple == currentTuple && !currentStable) {
			data, err := readUpdateData(sourceCtx, client, source.base+"download/"+tag+"/"+updateManifest)
			if err == nil {
				result.digest, err = installerDigest(data)
			}
			if err != nil {
				cancel()
				incomplete = true
				failures = append(failures, fmt.Errorf("%s：%w", source.name, err))
				continue
			}
			cancel()
			result.info = HostUpdateInfo{CurrentVersion: current, LatestVersion: version, Source: source.name, Available: true}
			result.tag = tag
			return result, nil
		}
		cancel()
		if result.info.Source == "" || versionOrder(tuple, latestTuple) > 0 {
			latestTuple = tuple
			result.info.LatestVersion = version
			result.info.Source = source.name
		}
	}
	if incomplete || result.info.Source == "" {
		return result, errors.Join(failures...)
	}
	return result, nil
}

func versionOrder(left, right [3]uint32) int {
	for i := range left {
		if left[i] < right[i] {
			return -1
		}
		if left[i] > right[i] {
			return 1
		}
	}
	return 0
}

func downloadHostUpdate(ctx context.Context, client *http.Client, update hostUpdate, path string) (string, error) {
	var failures []error
	for _, source := range []updateSource{cnbUpdates, githubUpdates} {
		sourceCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		err := downloadUpdateInstaller(sourceCtx, client, source.base+"download/"+update.tag+"/"+updateInstaller, update.digest, path)
		cancel()
		if err == nil {
			return source.name, nil
		}
		failures = append(failures, fmt.Errorf("%s：%w", source.name, err))
	}
	return "", errors.Join(failures...)
}

func downloadUpdateInstaller(ctx context.Context, client *http.Client, address string, expected [sha256.Size]byte, path string) error {
	resp, err := updateRequest(ctx, client, address)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下载返回 HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > updateFileLimit {
		return errors.New("安装包超过下载大小限制")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("无法创建临时更新文件")
	}
	hash := sha256.New()
	size, copied := io.Copy(io.MultiWriter(file, hash), io.LimitReader(resp.Body, updateFileLimit+1))
	closed := file.Close()
	switch {
	case copied != nil || closed != nil || (resp.ContentLength >= 0 && size != resp.ContentLength):
		err = errors.New("安装包下载未完成")
	case size == 0 || size > updateFileLimit:
		err = errors.New("安装包大小无效")
	case [sha256.Size]byte(hash.Sum(nil)) != expected:
		err = errors.New("安装包 SHA-256 校验失败")
	}
	if err != nil {
		if removeErr := os.Remove(path); removeErr != nil {
			return errors.Join(err, errors.New("无法清理未验证的临时安装包"))
		}
	}
	return err
}
