package com.limelight.preferences;

import android.app.Activity;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.pm.PackageManager;
import android.content.pm.ResolveInfo;
import android.net.Uri;
import android.os.Build;
import android.os.Handler;
import android.os.Looper;
import android.provider.Settings;
import android.widget.Toast;

import androidx.activity.result.ActivityResultLauncher;
import androidx.activity.result.contract.ActivityResultContracts;
import androidx.appcompat.app.AlertDialog;
import androidx.core.content.FileProvider;
import androidx.lifecycle.Lifecycle;
import androidx.preference.Preference;
import androidx.preference.PreferenceFragmentCompat;

import com.limelight.BuildConfig;
import com.limelight.R;

import java.io.File;
import java.io.IOException;

final class ArtemisUpdatePreference {
    static final String KEY = "pref_audesk_app_update";
    private static final String APK_MIME = "application/vnd.android.package-archive";

    private final PreferenceFragmentCompat fragment;
    private final Handler main = new Handler(Looper.getMainLooper());
    private final ActivityResultLauncher<Intent> installPermission;
    private Preference preference;
    private ArtemisUpdates.Release pendingPermission;

    ArtemisUpdatePreference(PreferenceFragmentCompat fragment) {
        this.fragment = fragment;
        installPermission = fragment.registerForActivityResult(new ActivityResultContracts.StartActivityForResult(),
                result -> {
                    ArtemisUpdates.Release release = pendingPermission;
                    pendingPermission = null;
                    if (release == null || !fragment.isAdded()) return;
                    if (canInstall(fragment.requireContext())) {
                        download(release);
                    } else {
                        preference.setEnabled(true);
                        preference.setSummary(R.string.artemis_update_permission_needed);
                    }
                });
    }

    static boolean available() {
        return BuildConfig.AUDESK_PUBLIC_UPDATES && !BuildConfig.ROOT_BUILD
                && ArtemisUpdates.PACKAGE_NAME.equals(BuildConfig.APPLICATION_ID);
    }

    void bind(Preference setting) {
        if (setting == null) return;
        setting.setVisible(available());
        if (!available()) return;
        preference = setting;
        preference.setSummary(fragment.getString(R.string.artemis_update_current, BuildConfig.VERSION_NAME));
        preference.setOnPreferenceClickListener(unused -> {
            check();
            return true;
        });
    }

    private void check() {
        preference.setEnabled(false);
        preference.setSummary(R.string.artemis_update_checking);
        new Thread(() -> {
            try {
                ArtemisUpdates.Release release = ArtemisUpdates.check(BuildConfig.VERSION_NAME);
                main.post(() -> showRelease(release));
            } catch (IOException e) {
                main.post(() -> showFailure(R.string.artemis_update_check_failed));
            }
        }, "ArtemisUpdateCheck").start();
    }

    private void showRelease(ArtemisUpdates.Release release) {
        if (!fragment.isAdded()) return;
        preference.setEnabled(true);
        if (release == null) {
            preference.setSummary(fragment.getString(R.string.artemis_update_up_to_date, BuildConfig.VERSION_NAME));
            return;
        }
        preference.setSummary(fragment.getString(R.string.artemis_update_available, release.version, release.source.name()));
        if (!isForeground()) return;
        new AlertDialog.Builder(fragment.requireContext())
                .setTitle(R.string.artemis_update_title)
                .setMessage(fragment.getString(R.string.artemis_update_available, release.version, release.source.name()))
                .setNegativeButton(android.R.string.cancel, null)
                .setPositiveButton(R.string.artemis_update_install, (dialog, which) -> requestInstall(release))
                .show();
    }

    private void requestInstall(ArtemisUpdates.Release release) {
        Context context = fragment.requireContext();
        if (canInstall(context)) {
            download(release);
            return;
        }
        pendingPermission = release;
        preference.setEnabled(false);
        preference.setSummary(R.string.artemis_update_permission_needed);
        Intent settings = new Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
                Uri.fromParts("package", context.getPackageName(), null));
        try {
            installPermission.launch(settings);
        } catch (RuntimeException e) {
            pendingPermission = null;
            showFailure(R.string.artemis_update_permission_needed);
        }
    }

    private void download(ArtemisUpdates.Release release) {
        Context application = fragment.requireContext().getApplicationContext();
        preference.setEnabled(false);
        preference.setSummary(R.string.artemis_update_downloading);
        new Thread(() -> {
            try {
                File apk = ArtemisUpdates.download(application, release);
                main.post(() -> openInstaller(apk));
            } catch (ArtemisUpdates.InvalidUpgradeException e) {
                main.post(() -> showFailure(R.string.artemis_update_incompatible));
            } catch (IOException | SecurityException e) {
                main.post(() -> showFailure(R.string.artemis_update_download_failed));
            }
        }, "ArtemisUpdateDownload").start();
    }

    private void openInstaller(File apk) {
        if (!isForeground()) {
            apk.delete();
            if (fragment.isAdded()) {
                preference.setEnabled(true);
                preference.setSummary(R.string.artemis_update_ready_to_retry);
            }
            return;
        }
        Context context = fragment.requireContext();
        try {
            if (!canInstall(context)) {
                apk.delete();
                showFailure(R.string.artemis_update_permission_needed);
                return;
            }
            Uri uri = FileProvider.getUriForFile(context, context.getPackageName() + ".fileprovider", apk);
            Intent install = new Intent(Intent.ACTION_VIEW).setDataAndType(uri, APK_MIME)
                    .addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION);
            ResolveInfo installer = context.getPackageManager().resolveActivity(install,
                    PackageManager.MATCH_SYSTEM_ONLY | PackageManager.MATCH_DEFAULT_ONLY);
            if (installer == null || installer.activityInfo == null) {
                apk.delete();
                showFailure(R.string.artemis_update_installer_unavailable);
                return;
            }
            install.setComponent(new ComponentName(installer.activityInfo.packageName, installer.activityInfo.name));
            fragment.startActivity(install);
            preference.setEnabled(true);
            preference.setSummary(R.string.artemis_update_installer_open);
        } catch (RuntimeException e) {
            apk.delete();
            showFailure(R.string.artemis_update_installer_unavailable);
        }
    }

    private boolean isForeground() {
        Activity activity = fragment.getActivity();
        return activity != null && !activity.isFinishing() && !activity.isDestroyed()
                && fragment.getLifecycle().getCurrentState().isAtLeast(Lifecycle.State.STARTED);
    }

    private void showFailure(int message) {
        if (!fragment.isAdded()) return;
        preference.setEnabled(true);
        preference.setSummary(message);
        if (isForeground()) {
            Toast.makeText(fragment.requireContext(), message, Toast.LENGTH_LONG).show();
        }
    }

    private static boolean canInstall(Context context) {
        return Build.VERSION.SDK_INT < 26 || context.getPackageManager().canRequestPackageInstalls();
    }
}
