package ops

import (
	"bufio"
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
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	serverAssetName    = "audesk-server-linux-amd64"
	manifestAssetName  = "SHA256SUMS.txt"
	maxManifestBytes   = 256 << 10
	maxBinaryBytes     = 128 << 20
	defaultHTTPTimeout = 30 * time.Second
)

type UpdateInfo struct {
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version"`
	Tag            string `json:"tag"`
	Source         string `json:"source"`
	Available      bool   `json:"available"`
	SHA256         string `json:"sha256,omitempty"`
	CheckedAt      int64  `json:"checked_at"`
}

type ResolvedRelease struct {
	Tag          string
	Version      string
	Source       string
	SHA256       string
	DownloadURLs []sourceURL
}

type sourceURL struct {
	Source string
	URL    string
}

type ReleaseClient struct {
	HTTP          *http.Client
	GitHubBaseURL string // optional override for tests, e.g. "http://127.0.0.1:..."
	CNBBaseURL    string // optional override for tests
	GitHubAPIURL  string // optional override for tests
}

func NewReleaseClient() *ReleaseClient {
	return &ReleaseClient{
		HTTP: &http.Client{
			Timeout: 3 * time.Minute,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 || !isAllowedReleaseRedirect(via[0].URL, req.URL) {
					return errors.New("untrusted release redirect")
				}
				return nil
			},
		},
	}
}

func isAllowedReleaseRedirect(from, to *url.URL) bool {
	if from.Hostname() == "127.0.0.1" || from.Hostname() == "::1" || from.Hostname() == "localhost" {
		return to.Hostname() == from.Hostname()
	}
	if to.Scheme != "https" || to.User != nil {
		return false
	}
	switch from.Hostname() {
	case "cnb.cool":
		return to.Hostname() == "cnb.cool" || to.Hostname() == "asset.cnb.cool"
	case "github.com", "api.github.com":
		return to.Hostname() == "github.com" ||
			to.Hostname() == "release-assets.githubusercontent.com" ||
			to.Hostname() == "objects.githubusercontent.com"
	default:
		return false
	}
}

func (c *ReleaseClient) httpClient() *http.Client {
	if c != nil && c.HTTP != nil {
		return c.HTTP
	}
	return NewReleaseClient().HTTP
}

func (c *ReleaseClient) githubReleaseBase(repo string) string {
	if c != nil && c.GitHubBaseURL != "" {
		return strings.TrimRight(c.GitHubBaseURL, "/") + "/"
	}
	return "https://github.com/" + repo + "/releases/"
}

func (c *ReleaseClient) cnbReleaseBase(repo string) string {
	if c != nil && c.CNBBaseURL != "" {
		return strings.TrimRight(c.CNBBaseURL, "/") + "/"
	}
	return "https://cnb.cool/" + repo + "/-/releases/"
}

func (c *ReleaseClient) githubLatestAPI(repo string) string {
	if c != nil && c.GitHubAPIURL != "" {
		return c.GitHubAPIURL
	}
	return "https://api.github.com/repos/" + repo + "/releases/latest"
}

func (c *ReleaseClient) mirrorOrder(mirror string) []string {
	switch normalizeMirror(mirror) {
	case "cnb":
		return []string{"cnb", "github"}
	case "github":
		return []string{"github"}
	default:
		return []string{"github", "cnb"}
	}
}

func (c *ReleaseClient) CheckUpdate(ctx context.Context, currentVersion, mirror, releaseRepo, cnbRepo string) (UpdateInfo, error) {
	if releaseRepo == "" {
		releaseRepo = DefaultReleaseRepo
	}
	if cnbRepo == "" {
		cnbRepo = DefaultCNBRepo
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	resolved, err := c.ResolveRelease(ctx, "latest", mirror, releaseRepo, cnbRepo)
	if err != nil {
		return UpdateInfo{}, err
	}
	_, stable, ok := parseVersionTuple(resolved.Version)
	available := ok && stable && compareVersions(currentVersion, resolved.Version) < 0
	return UpdateInfo{
		CurrentVersion: currentVersion,
		LatestVersion:  resolved.Version,
		Tag:            resolved.Tag,
		Source:         resolved.Source,
		Available:      available,
		SHA256:         resolved.SHA256,
		CheckedAt:      time.Now().Unix(),
	}, nil
}

// Reserve time for a second mirror if the preferred source stalls.
func (c *ReleaseClient) latestStable(ctx context.Context, source, releaseRepo, cnbRepo string, reserveFallback bool) (string, string, error) {
	if deadline, ok := ctx.Deadline(); ok && reserveFallback {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Until(deadline)/2)
		defer cancel()
	}
	tag, err := c.latestTag(ctx, source, releaseRepo, cnbRepo)
	if err != nil {
		return "", "", err
	}
	if _, stable, ok := parseVersionTuple(tag); !ok || !stable {
		return "", "", errors.New("未找到有效稳定版本")
	}
	digest, err := c.fetchServerDigest(ctx, source, tag, releaseRepo, cnbRepo)
	return tag, digest, err
}

func (c *ReleaseClient) ResolveRelease(ctx context.Context, tagOrLatest, mirror, releaseRepo, cnbRepo string) (ResolvedRelease, error) {
	if releaseRepo == "" {
		releaseRepo = DefaultReleaseRepo
	}
	if cnbRepo == "" {
		cnbRepo = DefaultCNBRepo
	}
	order := c.mirrorOrder(mirror)
	tag := strings.TrimSpace(tagOrLatest)
	if tag == "" {
		tag = "latest"
	}

	var resolvedTag, resolvedSource, sha string
	var errs []error
	if tag == "latest" {
		for i, src := range order {
			foundTag, digest, err := c.latestStable(ctx, src, releaseRepo, cnbRepo, i+1 < len(order))
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", src, err))
				continue
			}
			// If CNB is behind GitHub when mirror=cnb, check GitHub too when both are in order.
			if resolvedTag == "" || compareVersions(strings.TrimPrefix(resolvedTag, "v"), strings.TrimPrefix(foundTag, "v")) < 0 {
				resolvedTag = foundTag
				resolvedSource = src
				sha = digest
			}
			if src == "github" || len(order) == 1 {
				break
			}
		}
		if resolvedTag == "" {
			return ResolvedRelease{}, fmt.Errorf("检查最新版本失败: %w", errors.Join(errs...))
		}
	} else {
		if !reTag.MatchString(tag) {
			return ResolvedRelease{}, errors.New("版本标签格式无效（示例：v0.2.7）")
		}
		resolvedTag = tag
		for _, src := range order {
			digest, err := c.fetchServerDigest(ctx, src, resolvedTag, releaseRepo, cnbRepo)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s manifest: %w", src, err))
				continue
			}
			resolvedSource = src
			sha = digest
			break
		}
		if sha == "" {
			return ResolvedRelease{}, fmt.Errorf("无法获取 %s 的校验清单: %w", resolvedTag, errors.Join(errs...))
		}
	}

	var urls []sourceURL
	for _, src := range order {
		urls = append(urls, sourceURL{
			Source: src,
			URL:    c.downloadURL(src, resolvedTag, serverAssetName, releaseRepo, cnbRepo),
		})
	}
	return ResolvedRelease{
		Tag:          resolvedTag,
		Version:      strings.TrimPrefix(resolvedTag, "v"),
		Source:       strings.ToUpper(resolvedSource),
		SHA256:       sha,
		DownloadURLs: urls,
	}, nil
}

func (c *ReleaseClient) DownloadVerifiedServer(ctx context.Context, rel ResolvedRelease, destPath string) (string, error) {
	if len(rel.SHA256) != 64 {
		return "", errors.New("missing expected SHA-256")
	}
	var errs []error
	for _, item := range rel.DownloadURLs {
		if err := c.downloadAndVerify(ctx, item.URL, rel.SHA256, destPath); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", item.Source, err))
			_ = os.Remove(destPath)
			continue
		}
		return strings.ToUpper(item.Source), nil
	}
	return "", fmt.Errorf("下载并校验 %s 失败: %w", serverAssetName, errors.Join(errs...))
}

func (c *ReleaseClient) downloadURL(source, tag, asset, releaseRepo, cnbRepo string) string {
	base := c.githubReleaseBase(releaseRepo)
	if source == "cnb" {
		base = c.cnbReleaseBase(cnbRepo)
	}
	return base + "download/" + tag + "/" + asset
}

func (c *ReleaseClient) latestTag(ctx context.Context, source, releaseRepo, cnbRepo string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, defaultHTTPTimeout)
	defer cancel()

	client := c.httpClient()
	if source == "cnb" {
		noFollow := *client
		noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.cnbReleaseBase(cnbRepo)+"latest", nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("User-Agent", "AuDesk-VPS-Updater")
		resp, err := noFollow.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		loc, err := resp.Location()
		if resp.StatusCode < 300 || resp.StatusCode >= 400 || err != nil {
			return "", fmt.Errorf("CNB latest returned HTTP %d", resp.StatusCode)
		}
		tag := loc.Path
		if idx := strings.LastIndex(tag, "/tag/"); idx >= 0 {
			tag = tag[idx+len("/tag/"):]
		}
		tag = strings.Trim(tag, "/")
		if !reTag.MatchString(tag) {
			return "", fmt.Errorf("invalid CNB release tag %q", tag)
		}
		return tag, nil
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.githubLatestAPI(releaseRepo), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "AuDesk-VPS-Updater")
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub latest returned HTTP %d", resp.StatusCode)
	}
	var payload struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxManifestBytes)).Decode(&payload); err != nil {
		return "", err
	}
	if payload.Draft || payload.Prerelease || !reTag.MatchString(payload.TagName) {
		return "", fmt.Errorf("invalid GitHub release tag %q", payload.TagName)
	}
	return payload.TagName, nil
}

func (c *ReleaseClient) fetchServerDigest(ctx context.Context, source, tag, releaseRepo, cnbRepo string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, defaultHTTPTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.downloadURL(source, tag, manifestAssetName, releaseRepo, cnbRepo), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "AuDesk-VPS-Updater")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return "", err
	}
	if len(body) > maxManifestBytes {
		return "", errors.New("manifest too large")
	}
	return parseManifestSHA256(string(body), serverAssetName)
}

func parseManifestSHA256(manifest, assetName string) (string, error) {
	scanner := bufio.NewScanner(strings.NewReader(manifest))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		hash := strings.ToLower(fields[0])
		name := strings.TrimPrefix(fields[1], "*")
		if name != assetName {
			continue
		}
		if len(hash) != 64 {
			return "", errors.New("invalid manifest sha256 length")
		}
		if _, err := hex.DecodeString(hash); err != nil {
			return "", errors.New("invalid manifest sha256 hex")
		}
		return hash, nil
	}
	return "", fmt.Errorf("asset %s not found in SHA256SUMS.txt", assetName)
}

func (c *ReleaseClient) downloadAndVerify(ctx context.Context, rawURL, expectedSHA, destPath string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "AuDesk-VPS-Updater")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0700)
	if err != nil {
		return err
	}
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(f, hasher), io.LimitReader(resp.Body, maxBinaryBytes+1))
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if written == 0 || written > maxBinaryBytes {
		return errors.New("downloaded binary size out of bounds")
	}
	actual := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(actual, expectedSHA) {
		return fmt.Errorf("SHA-256 mismatch (got %s)", actual)
	}
	return nil
}

func parseVersionTuple(v string) ([3]uint64, bool, bool) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	m := reVersion.FindStringSubmatch(v)
	if m == nil {
		return [3]uint64{}, false, false
	}
	var out [3]uint64
	for i := 0; i < 3; i++ {
		n, err := strconv.ParseUint(m[i+1], 10, 64)
		if err != nil {
			return [3]uint64{}, false, false
		}
		out[i] = n
	}
	return out, m[4] == "", true
}

// compareVersions returns -1 if a < b, 0 if equal, 1 if a > b.
func compareVersions(a, b string) int {
	va, stableA, okA := parseVersionTuple(a)
	vb, stableB, okB := parseVersionTuple(b)
	if !okA || !okB {
		return strings.Compare(strings.TrimPrefix(a, "v"), strings.TrimPrefix(b, "v"))
	}
	for i := 0; i < 3; i++ {
		if va[i] < vb[i] {
			return -1
		}
		if va[i] > vb[i] {
			return 1
		}
	}
	if stableA != stableB {
		if !stableA {
			return -1
		}
		return 1
	}
	return 0
}
