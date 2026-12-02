package com.limelight.preferences;

import android.app.Activity;
import android.app.AlertDialog;
import android.app.ProgressDialog;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.content.Context;
import android.content.Intent;
import android.os.Build;
import android.text.InputType;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.Toast;

import androidx.fragment.app.Fragment;

import com.google.zxing.integration.android.IntentIntegrator;
import com.google.zxing.integration.android.IntentResult;
import com.limelight.LimeLog;
import com.limelight.R;
import com.limelight.binding.PlatformBinding;
import com.limelight.computers.ComputerManagerService;
import com.limelight.nvstream.ApolloIceRoute;
import com.limelight.nvstream.ApolloRouteSelector;
import com.limelight.nvstream.ApolloRouteStore;
import com.limelight.nvstream.http.ComputerDetails;
import com.limelight.nvstream.http.LimelightCryptoProvider;
import com.limelight.nvstream.http.NvHTTP;

import java.util.List;

/**
 * Reusable dialog and QR scanner bridge for binding/managing AuDesk v2 hosts
 * at runtime (zero hardcoded BuildConfig URLs or fingerprints).
 */
public final class AuDeskBindDialog {
    private AuDeskBindDialog() {}

    public static void show(Activity activity,
                            ComputerManagerService.ComputerManagerBinder managerBinder,
                            Runnable onChanged) {
        showInternal(activity, null, managerBinder, onChanged);
    }

    public static void showFromFragment(Fragment fragment, Runnable onChanged) {
        Activity activity = fragment.getActivity();
        if (activity == null || activity.isFinishing()) return;
        showInternal(activity, fragment, null, onChanged);
    }

    private static void showInternal(Activity activity,
                                     Fragment fragment,
                                     ComputerManagerService.ComputerManagerBinder managerBinder,
                                     Runnable onChanged) {
        if (activity == null || activity.isFinishing()) return;
        ApolloRouteStore.init(activity);

        LinearLayout container = new LinearLayout(activity);
        container.setOrientation(LinearLayout.VERTICAL);
        int pad = (int) (20 * activity.getResources().getDisplayMetrics().density);
        container.setPadding(pad, pad / 2, pad, pad / 4);

        final EditText input = new EditText(activity);
        input.setHint(R.string.audesk_bind_hint);
        input.setInputType(InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_URI);
        input.setSingleLine(false);
        input.setMaxLines(4);

        String clip = readClipboardPairUri(activity);
        if (clip != null) {
            input.setText(clip);
        }
        container.addView(input);

        List<ApolloRouteStore.Profile> existing = ApolloRouteStore.listProfiles(activity);
        AlertDialog.Builder builder = new AlertDialog.Builder(activity)
                .setTitle(R.string.audesk_bind_title)
                .setView(container)
                .setPositiveButton(R.string.audesk_bind_submit, (d, which) -> {
                    String raw = input.getText().toString().trim();
                    claimInBackground(activity, raw, managerBinder, onChanged);
                })
                .setNeutralButton(R.string.audesk_bind_scan_qr, (d, which) ->
                        launchQrScanner(activity, fragment))
                .setNegativeButton(existing.isEmpty()
                        ? activity.getString(android.R.string.cancel)
                        : activity.getString(R.string.audesk_bind_manage, existing.size()),
                        (d, which) -> {
                            if (!existing.isEmpty()) {
                                showManageDialog(activity, onChanged);
                            }
                        });
        builder.show();
    }

    public static void showManageDialog(Activity activity, Runnable onChanged) {
        List<ApolloRouteStore.Profile> profiles = ApolloRouteStore.listProfiles(activity);
        if (profiles.isEmpty()) {
            Toast.makeText(activity, R.string.audesk_manage_empty, Toast.LENGTH_SHORT).show();
            return;
        }
        String[] labels = new String[profiles.size()];
        for (int i = 0; i < profiles.size(); i++) {
            ApolloRouteStore.Profile p = profiles.get(i);
            String shortCert = p.apolloCertSha256.length() > 12
                    ? p.apolloCertSha256.substring(0, 12) + "…"
                    : p.apolloCertSha256;
            labels[i] = p.hostName + "\n" + p.serverUrl + " (" + shortCert + ")";
        }
        new AlertDialog.Builder(activity)
                .setTitle(R.string.audesk_manage_title)
                .setItems(labels, (dialog, which) -> {
                    ApolloRouteStore.Profile target = profiles.get(which);
                    new AlertDialog.Builder(activity)
                            .setMessage(activity.getString(R.string.audesk_unbind_confirm, target.hostName))
                            .setPositiveButton(android.R.string.ok, (d2, w2) -> {
                                ApolloRouteStore.removeProfile(activity, target.apolloCertSha256);
                                Toast.makeText(activity,
                                        activity.getString(R.string.audesk_unbound_toast, target.hostName),
                                        Toast.LENGTH_SHORT).show();
                                if (onChanged != null) onChanged.run();
                            })
                            .setNegativeButton(android.R.string.cancel, null)
                            .show();
                })
                .setNegativeButton(android.R.string.cancel, null)
                .show();
    }

    public static void launchQrScanner(Activity activity, Fragment fragment) {
        IntentIntegrator integrator = fragment != null
                ? IntentIntegrator.forSupportFragment(fragment)
                : new IntentIntegrator(activity);
        integrator.setDesiredBarcodeFormats(IntentIntegrator.QR_CODE);
        integrator.setPrompt(activity.getString(R.string.audesk_scan_prompt));
        integrator.setBeepEnabled(false);
        integrator.setOrientationLocked(false);
        integrator.initiateScan();
    }

    /** Returns true if the activity result belonged to the AuDesk QR scanner. */
    public static boolean handleActivityResult(Activity activity,
                                               int requestCode,
                                               int resultCode,
                                               Intent data,
                                               ComputerManagerService.ComputerManagerBinder managerBinder,
                                               Runnable onChanged) {
        IntentResult result = IntentIntegrator.parseActivityResult(requestCode, resultCode, data);
        if (result == null) return false;
        String contents = result.getContents();
        if (contents != null && !contents.trim().isEmpty()) {
            claimInBackground(activity, contents.trim(), managerBinder, onChanged);
        }
        return true;
    }

    public static void claimInBackground(Activity activity,
                                         String rawUri,
                                         ComputerManagerService.ComputerManagerBinder managerBinder,
                                         Runnable onChanged) {
        if (activity == null || activity.isFinishing()) return;
        ProgressDialog progress = new ProgressDialog(activity);
        progress.setMessage(activity.getString(R.string.audesk_bind_progress));
        progress.setCancelable(false);
        progress.show();

        Context appCtx = activity.getApplicationContext();
        String deviceName = Build.MODEL != null && !Build.MODEL.trim().isEmpty() ? Build.MODEL.trim() : "Artemis-Android";

        new Thread(() -> {
            ApolloRouteStore.Profile bound = null;
            String errorMsg = null;
            try {
                LimelightCryptoProvider crypto = PlatformBinding.getCryptoProvider(appCtx);
                bound = ApolloRouteStore.claimPairUri(appCtx, rawUri, deviceName, crypto);

                // Best-effort auto-add into Moonlight's PC database (works both on LAN and over 5G Relay).
                if (managerBinder != null) {
                    tryAddBoundHost(bound, crypto, managerBinder);
                }
            } catch (Exception e) {
                LimeLog.warning("AuDesk pair claim failed: " + e.getMessage());
                errorMsg = e.getMessage() != null ? e.getMessage() : e.getClass().getSimpleName();
            }

            final ApolloRouteStore.Profile finalProfile = bound;
            final String finalErr = errorMsg;
            activity.runOnUiThread(() -> {
                if (progress.isShowing()) {
                    try {
                        progress.dismiss();
                    } catch (IllegalArgumentException ignored) {}
                }
                if (finalProfile != null) {
                    Toast.makeText(activity,
                            activity.getString(R.string.audesk_bind_success, finalProfile.hostName),
                            Toast.LENGTH_LONG).show();
                    if (onChanged != null) onChanged.run();
                } else {
                    Toast.makeText(activity,
                            activity.getString(R.string.audesk_bind_failed, finalErr),
                            Toast.LENGTH_LONG).show();
                }
            });
        }, "AuDeskPairClaim").start();
    }

    private static void tryAddBoundHost(ApolloRouteStore.Profile profile,
                                        LimelightCryptoProvider crypto,
                                        ComputerManagerService.ComputerManagerBinder managerBinder) {
        try {
            // 1. Prefer verified LAN IP if reachable right now.
            ComputerDetails.AddressTuple lanAddr = ApolloRouteSelector.discoverVerifiedLanAddressV2(profile, crypto, null);
            if (lanAddr != null) {
                ComputerDetails details = new ComputerDetails();
                details.manualAddress = lanAddr;
                if (managerBinder.addComputerBlocking(details)) return;
            }
            // 2. Otherwise establish a brief AuDesk UDP Relay tunnel to add the host remotely!
            if (ApolloIceRoute.hasActiveBridge()) return;
            for (boolean ipv6 : new boolean[]{true, false}) {
                if (!profile.hasRelay(ipv6)) continue;
                try (ApolloIceRoute bridge = ApolloIceRoute.connectRelayV2(profile, ipv6, crypto, null)) {
                    if (bridge == null) continue;
                    ComputerDetails details = new ComputerDetails();
                    details.manualAddress = new ComputerDetails.AddressTuple("127.0.0.1", NvHTTP.DEFAULT_HTTP_PORT);
                    if (managerBinder.addComputerBlocking(details)) return;
                }
            }
        } catch (Exception e) {
            LimeLog.info("Auto-add bound AuDesk host skipped: " + e.getMessage());
        }
    }

    private static String readClipboardPairUri(Context context) {
        try {
            ClipboardManager cm = (ClipboardManager) context.getSystemService(Context.CLIPBOARD_SERVICE);
            if (cm == null || !cm.hasPrimaryClip()) return null;
            ClipData clip = cm.getPrimaryClip();
            if (clip == null || clip.getItemCount() == 0) return null;
            CharSequence text = clip.getItemAt(0).coerceToText(context);
            if (text == null) return null;
            String s = text.toString().trim();
            return s.startsWith("audesk://pair?") ? s : null;
        } catch (Exception ignored) {
            return null;
        }
    }
}
