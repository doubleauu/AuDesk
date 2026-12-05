package com.limelight.preferences;

import android.content.Context;
import android.content.pm.PackageInfo;
import android.content.pm.PackageManager;
import android.content.pm.Signature;
import android.os.Build;

import androidx.core.content.pm.PackageInfoCompat;

import org.json.JSONException;
import org.json.JSONObject;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.Arrays;
import java.util.HashSet;
import java.util.concurrent.TimeUnit;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

import okhttp3.HttpUrl;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.Response;
import okhttp3.ResponseBody;

final class ArtemisUpdates {
    static final String PACKAGE_NAME = "io.github.doubleauu.artemis";
    private static final String CNB_TAG_PATH = "/doubleauu/AuDesk/-/releases/tag/";
    private static final String GITHUB_LATEST = "https://api.github.com/repos/doubleauu/AuDesk/releases/latest";
    private static final String CHECKSUMS = "SHA256SUMS.txt";
    private static final int METADATA_LIMIT = 256 * 1024;
    private static final long APK_LIMIT = 128 * 1024 * 1024;
    private static final Pattern TAG = Pattern.compile("v\\d{1,9}\\.\\d{1,9}\\.\\d{1,9}");
    private static final Pattern VERSION = Pattern.compile("\\d{1,9}(?:\\.\\d{1,9}){2,3}");
    private static final Pattern APK = Pattern.compile("(?i)^([0-9a-f]{64})[ \\t]+\\*?(Artemis-AU-("
            + VERSION.pattern() + ")-generic-arm64\\.apk)$");
    private static final OkHttpClient HTTP = new OkHttpClient.Builder()
            .followRedirects(false).followSslRedirects(false)
            .connectTimeout(6, TimeUnit.SECONDS).readTimeout(10, TimeUnit.SECONDS)
            .callTimeout(10, TimeUnit.SECONDS).build();
    private static final OkHttpClient DOWNLOAD_HTTP = HTTP.newBuilder()
            .callTimeout(90, TimeUnit.SECONDS).build();

    enum Source {
        CNB("https://cnb.cool/doubleauu/AuDesk/-/releases/"),
        GitHub("https://github.com/doubleauu/AuDesk/releases/");

        final String base;

        Source(String base) {
            this.base = base;
        }
    }

    static final class Release {
        final String tag;
        final String version;
        final String filename;
        final byte[] checksum;
        final Source source;

        Release(String tag, String version, String filename, byte[] checksum, Source source) {
            this.tag = tag;
            this.version = version;
            this.filename = filename;
            this.checksum = checksum;
            this.source = source;
        }

        String downloadUrl(Source mirror, String name) {
            return mirror.base + "download/" + tag + "/" + name;
        }
    }

    static final class InvalidUpgradeException extends IOException {
        InvalidUpgradeException() {
            super("The APK is not an upgrade signed with the installed app's certificate.");
        }
    }

    private ArtemisUpdates() {}

    static Release check(String currentVersion) throws IOException {
        IOException failure = null;
        boolean checked = false;
        for (Source source : Source.values()) {
            try {
                String tag = latestTag(source);
                Release release = parseManifest(tag, source, readText(HTTP, source,
                        source.base + "download/" + tag + "/" + CHECKSUMS));
                if (isNewerVersion(release.version, currentVersion)) {
                    return release;
                }
                checked = true;
            } catch (IOException e) {
                failure = e;
            }
        }
        if (checked) {
            return null;
        }
        throw new IOException("No update source supplied a signed APK checksum.", failure);
    }

    private static String latestTag(Source source) throws IOException {
        String tag;
        if (source == Source.CNB) {
            String address = source.base + "latest";
            try (Response response = request(HTTP, address)) {
                String location = response.header("Location");
                HttpUrl target = location == null ? null : response.request().url().resolve(location);
                if (!response.isRedirect() || !isHttpsHost(target, "cnb.cool")
                        || !target.encodedPath().startsWith(CNB_TAG_PATH)) {
                    throw new IOException("CNB did not return a public release tag.");
                }
                tag = target.encodedPath().substring(CNB_TAG_PATH.length());
            }
        } else {
            try {
                JSONObject release = new JSONObject(readText(HTTP, null, GITHUB_LATEST));
                if (release.optBoolean("draft") || release.optBoolean("prerelease")) {
                    throw new IOException("GitHub did not return a stable release.");
                }
                tag = release.getString("tag_name");
            } catch (JSONException e) {
                throw new IOException("Invalid GitHub release metadata.");
            }
        }
        if (!TAG.matcher(tag).matches()) {
            throw new IOException("Invalid stable release tag.");
        }
        return tag;
    }

    static Release parseManifest(String tag, Source source, String text) throws IOException {
        if (!TAG.matcher(tag).matches()) {
            throw new IOException("Invalid stable release tag.");
        }
        Release release = null;
        for (String line : text.split("\\r?\\n")) {
            Matcher entry = APK.matcher(line);
            if (!entry.matches()) {
                continue;
            }
            if (release != null) {
                throw new IOException("The release contains multiple Artemis AU APKs.");
            }
            String hash = entry.group(1);
            byte[] digest = new byte[32];
            for (int i = 0; i < digest.length; i++) {
                digest[i] = (byte) Integer.parseInt(hash.substring(i * 2, i * 2 + 2), 16);
            }
            release = new Release(tag, entry.group(3), entry.group(2), digest, source);
        }
        if (release == null) {
            throw new IOException("The release does not contain a signed Artemis AU APK.");
        }
        return release;
    }

    static boolean isNewerVersion(String candidate, String current) throws IOException {
        if (candidate == null || current == null
                || !VERSION.matcher(candidate).matches() || !VERSION.matcher(current).matches()) {
            throw new IOException("Invalid Artemis AU version.");
        }
        String[] next = candidate.split("\\.");
        String[] installed = current.split("\\.");
        for (int i = 0; i < Math.max(next.length, installed.length); i++) {
            int left = i < next.length ? Integer.parseInt(next[i]) : 0;
            int right = i < installed.length ? Integer.parseInt(installed[i]) : 0;
            if (left != right) {
                return left > right;
            }
        }
        return false;
    }

    static File download(Context context, Release release) throws IOException {
        File directory = new File(context.getCacheDir(), "artemis-updates");
        if (!directory.isDirectory() && !directory.mkdirs() && !directory.isDirectory()) {
            throw new IOException("Cannot create the update cache.");
        }
        File target = File.createTempFile("artemis-", ".apk", directory);
        boolean keep = false;
        try {
            IOException failure = null;
            for (Source source : Source.values()) {
                try {
                    downloadApk(source, release, target);
                } catch (IOException e) {
                    failure = e;
                    continue;
                }
                verifyInstalledPackage(context, release, target);
                keep = true;
                return target;
            }
            throw new IOException("No update source supplied the verified APK.", failure);
        } finally {
            if (!keep) {
                target.delete();
            }
        }
    }

    private static void downloadApk(Source source, Release release, File target) throws IOException {
        MessageDigest sha256;
        try {
            sha256 = MessageDigest.getInstance("SHA-256");
        } catch (NoSuchAlgorithmException e) {
            throw new IOException(e);
        }
        try (Response response = openAsset(DOWNLOAD_HTTP, source, release.downloadUrl(source, release.filename));
             FileOutputStream output = new FileOutputStream(target)) {
            ResponseBody body = response.body();
            if (!response.isSuccessful() || body == null || body.contentLength() > APK_LIMIT) {
                throw new IOException("APK download unavailable.");
            }
            long count = copyBounded(body.byteStream(), output, sha256, APK_LIMIT);
            if (count == 0 || (body.contentLength() != -1 && count != body.contentLength())
                    || !MessageDigest.isEqual(sha256.digest(), release.checksum)) {
                throw new IOException("APK checksum or size mismatch.");
            }
        }
    }

    @SuppressWarnings("deprecation")
    static void verifyInstalledPackage(Context context, Release release, File apk) throws IOException {
        PackageManager manager = context.getPackageManager();
        int flags = Build.VERSION.SDK_INT >= 28 ? PackageManager.GET_SIGNING_CERTIFICATES : PackageManager.GET_SIGNATURES;
        PackageInfo installed;
        try {
            installed = manager.getPackageInfo(context.getPackageName(), flags);
        } catch (PackageManager.NameNotFoundException e) {
            throw new InvalidUpgradeException();
        }
        PackageInfo update = manager.getPackageArchiveInfo(apk.getAbsolutePath(), flags);
        if (update == null || !PACKAGE_NAME.equals(installed.packageName) || !installed.packageName.equals(update.packageName)
                || !release.version.equals(update.versionName)
                || PackageInfoCompat.getLongVersionCode(update) <= PackageInfoCompat.getLongVersionCode(installed)
                || !sameSigners(signers(installed), signers(update))) {
            throw new InvalidUpgradeException();
        }
    }

    @SuppressWarnings("deprecation")
    private static Signature[] signers(PackageInfo info) {
        if (Build.VERSION.SDK_INT < 28) {
            return info.signatures;
        }
        return info.signingInfo == null ? null : info.signingInfo.getApkContentsSigners();
    }

    static boolean sameSigners(Signature[] installed, Signature[] downloaded) {
        return installed != null && downloaded != null && installed.length > 0 && downloaded.length > 0
                && new HashSet<>(Arrays.asList(installed)).equals(new HashSet<>(Arrays.asList(downloaded)));
    }

    private static String readText(OkHttpClient client, Source source, String address) throws IOException {
        try (Response response = openAsset(client, source, address);
             ByteArrayOutputStream output = new ByteArrayOutputStream()) {
            ResponseBody body = response.body();
            if (!response.isSuccessful() || body == null) {
                throw new IOException("Update metadata unavailable.");
            }
            copyBounded(body.byteStream(), output, null, METADATA_LIMIT);
            return new String(output.toByteArray(), StandardCharsets.UTF_8);
        }
    }

    private static Response openAsset(OkHttpClient client, Source source, String address) throws IOException {
        Response response = request(client, address);
        if (source == null || !response.isRedirect()) {
            return response;
        }
        String location = response.header("Location");
        HttpUrl addressUrl = location == null ? null : response.request().url().resolve(location);
        response.close();
        if (!allowedRedirect(source, addressUrl)) {
            throw new IOException("The download redirected outside the release CDN.");
        }
        return request(client, addressUrl.toString());
    }

    static boolean allowedRedirect(Source source, HttpUrl url) {
        return source == Source.CNB ? isHttpsHost(url, "asset.cnb.cool")
                : isHttpsHost(url, "release-assets.githubusercontent.com") || isHttpsHost(url, "objects.githubusercontent.com");
    }

    private static boolean isHttpsHost(HttpUrl url, String host) {
        return url != null && url.isHttps() && url.port() == 443 && host.equals(url.host())
                && url.username().isEmpty() && url.password().isEmpty();
    }

    private static Response request(OkHttpClient client, String url) throws IOException {
        return client.newCall(new Request.Builder().url(url).header("User-Agent", "Artemis-AU-Updater").build()).execute();
    }

    private static long copyBounded(InputStream input, java.io.OutputStream output, MessageDigest hash, long limit)
            throws IOException {
        long total = 0;
        byte[] buffer = new byte[8192];
        int count;
        while ((count = input.read(buffer)) != -1) {
            total += count;
            if (total > limit) {
                throw new IOException("Update file exceeds the size limit.");
            }
            output.write(buffer, 0, count);
            if (hash != null) {
                hash.update(buffer, 0, count);
            }
        }
        return total;
    }
}
