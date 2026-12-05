package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type updateRoundTripper func(*http.Request) (*http.Response, error)

func (f updateRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func updateResponse(status int, content string) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Header:        make(http.Header),
		Body:          io.NopCloser(strings.NewReader(content)),
		ContentLength: int64(len(content)),
	}
}

func TestFindHostUpdatePrefersCNBAndUsesStableVersions(t *testing.T) {
	const tag = "v0.2.10"
	digest := sha256.Sum256([]byte("fixture installer"))
	client := &http.Client{Transport: updateRoundTripper(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case cnbRelease + "latest":
			response := updateResponse(http.StatusTemporaryRedirect, "")
			response.Request = req
			response.Header.Set("Location", "/doubleauu/AuDesk/-/releases/tag/"+tag)
			return response, nil
		case cnbRelease + "download/" + tag + "/" + updateManifest:
			return updateResponse(http.StatusOK, fmt.Sprintf("%x  %s\r\n", digest, updateInstaller)), nil
		default:
			t.Errorf("unexpected request: %s", req.URL)
			return updateResponse(http.StatusNotFound, ""), nil
		}
	})}
	update, err := findHostUpdate(context.Background(), client, "0.2.9")
	if err != nil || !update.info.Available || update.info.Source != "CNB" || update.info.LatestVersion != "0.2.10" || update.digest != digest {
		t.Fatalf("unexpected update %+v: %v", update, err)
	}
}

func TestFindHostUpdateUsesGitHubWhenCNBIsStale(t *testing.T) {
	const tag = "v0.2.4"
	digest := sha256.Sum256([]byte("fixture installer"))
	client := &http.Client{Transport: updateRoundTripper(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case cnbRelease + "latest":
			response := updateResponse(http.StatusTemporaryRedirect, "")
			response.Request = req
			response.Header.Set("Location", "/doubleauu/AuDesk/-/releases/tag/v0.2.3")
			return response, nil
		case githubLatest:
			return updateResponse(http.StatusOK, `{"tag_name":"v0.2.4","draft":false,"prerelease":false}`), nil
		case githubRelease + "download/" + tag + "/" + updateManifest:
			return updateResponse(http.StatusOK, fmt.Sprintf("%x *%s\n", digest, updateInstaller)), nil
		default:
			t.Errorf("unexpected request: %s", req.URL)
			return updateResponse(http.StatusNotFound, ""), nil
		}
	})}
	update, err := findHostUpdate(context.Background(), client, "0.2.3")
	if err != nil || !update.info.Available || update.info.Source != "GitHub" || update.tag != tag || update.digest != digest {
		t.Fatalf("unexpected update %+v: %v", update, err)
	}
}

func TestDownloadHostUpdateKeepsVersionAndDigestOnFallback(t *testing.T) {
	const (
		tag      = "v0.2.4"
		expected = "fixture installer"
	)
	for _, test := range []struct {
		name           string
		githubContents string
		wantError      bool
	}{
		{"correct fallback", expected, false},
		{"wrong digest on both sources", "unverified bytes", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			requests := 0
			client := &http.Client{Transport: updateRoundTripper(func(req *http.Request) (*http.Response, error) {
				requests++
				want := "download/" + tag + "/" + updateInstaller
				switch req.URL.String() {
				case cnbRelease + want:
					return updateResponse(http.StatusOK, "stale mirror"), nil
				case githubRelease + want:
					return updateResponse(http.StatusOK, test.githubContents), nil
				default:
					t.Errorf("unexpected request: %s", req.URL)
					return updateResponse(http.StatusNotFound, ""), nil
				}
			})}
			update := hostUpdate{tag: tag, digest: sha256.Sum256([]byte(expected))}
			path := filepath.Join(t.TempDir(), updateInstaller)
			source, err := downloadHostUpdate(context.Background(), client, update, path)
			if requests != 2 {
				t.Fatalf("got %d requests, want 2", requests)
			}
			if test.wantError {
				if err == nil {
					t.Fatal("unverified installer was accepted")
				}
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("unverified installer still exists: %v", err)
				}
				return
			}
			body, readErr := os.ReadFile(path)
			if err != nil || readErr != nil || source != "GitHub" || string(body) != expected {
				t.Fatalf("fallback: source=%q error=%v readError=%v", source, err, readErr)
			}
		})
	}
}

func TestUpdateRejectsUnexpectedRedirectAndManifest(t *testing.T) {
	origin := &url.URL{Scheme: "https", Host: "cnb.cool"}
	for _, host := range []string{"asset.cnb.cool.evil.example", "127.0.0.1", "release-assets.githubusercontent.com"} {
		if isUpdateRedirect(origin, &url.URL{Scheme: "https", Host: host}) {
			t.Errorf("accepted unexpected CDN host %s", host)
		}
	}
	if isUpdateRedirect(origin, &url.URL{Scheme: "http", Host: "asset.cnb.cool"}) {
		t.Error("accepted non-HTTPS CDN redirect")
	}
	hash := strings.Repeat("0", 64)
	for _, manifest := range []string{
		hash + "  other.exe",
		hash + hash + "  " + updateInstaller,
		hash + "  " + updateInstaller + "\n" + hash + "  " + updateInstaller,
	} {
		if _, err := installerDigest([]byte(manifest)); err == nil {
			t.Errorf("accepted invalid manifest %q", manifest)
		}
	}
}
