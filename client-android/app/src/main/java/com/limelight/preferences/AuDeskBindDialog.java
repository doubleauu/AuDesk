package com.limelight.preferences;

import android.app.Activity;
import android.app.AlertDialog;
import android.app.ProgressDialog;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.ServiceConnection;
import android.os.Build;
import android.os.IBinder;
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
import com.limelight.nvstream.ApolloRouteStore;
import com.limelight.nvstream.AuDeskBridgeManager;
import com.limelight.nvstream.http.ComputerDetails;
import com.limelight.nvstream.http.LimelightCryptoProvider;
import com.limelight.nvstream.http.PairingManager;

import java.util.List;
import java.util.concurrent.atomic.AtomicBoolean;

/**
 * Reusable dialog, pre-network confirmation prompt, pending-host reconciler, and QR scanner bridge
 * for binding/managing AuDesk v2 hosts at runtime (zero hardcoded BuildConfig secrets).
 */
public final class AuDeskBindDialog {
    private static final AtomicBoolean RECONCILING = new AtomicBoolean(false);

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
                    confirmAndClaim(activity, raw, managerBinder, onChanged);
                })
                .setNeutralButton(R.string.audesk_bind_scan_qr, (d, which) ->
                        launchQrScanner(activity, fragment))
                .setNegativeButton(existing.isEmpty()
                        ? activity.getString(android.R.string.cancel)
                        : activity.getString(R.string.audesk_bind_manage, existing.size()),
                        (d, which) -> {
                            if (!existing.isEmpty()) {
                                showManageDialog(activity, managerBinder, onChanged);
                            }
                        });
        builder.show();
    }

    public static void showManageDialog(Activity activity, Runnable onChanged) {
        showManageDialog(activity, null, onChanged);
    }

    public static void showManageDialog(Activity activity,
                                        ComputerManagerService.ComputerManagerBinder managerBinder,
                                        Runnable onChanged) {
        if (activity == null || activity.isFinishing()) return;
        ApolloRouteStore.init(activity);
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
            String stateLabel;
            if (p.pendingPcAdd) {
                stateLabel = activity.getString(R.string.audesk_status_pending_add);
            } else if (!p.apolloPaired) {
                stateLabel = activity.getString(R.string.audesk_status_need_pin);
            } else {
                stateLabel = activity.getString(R.string.audesk_status_paired);
            }
            labels[i] = p.hostName + " (" + shortCert + ")\n" + p.serverUrl + "\n" + stateLabel;
        }
        new AlertDialog.Builder(activity)
                .setTitle(R.string.audesk_manage_title)
                .setItems(labels, (dialog, which) -> {
                    ApolloRouteStore.Profile target = profiles.get(which);
                    showHostActionsDialog(activity, target, managerBinder, onChanged);
                })
                .setNegativeButton(android.R.string.cancel, null)
                .show();
    }

    private static void showHostActionsDialog(Activity activity,
                                              ApolloRouteStore.Profile target,
                                              ComputerManagerService.ComputerManagerBinder managerBinder,
                                              Runnable onChanged) {
        if (managerBinder != null) {
            CharSequence[] actions = new CharSequence[]{
                    activity.getString(R.string.audesk_manage_action_retry_add),
                    activity.getString(R.string.audesk_manage_action_unbind)
            };
            new AlertDialog.Builder(activity)
                    .setTitle(target.hostName)
                    .setItems(actions, (d, idx) -> {
                        if (idx == 0) {
                            retryAddInBackground(activity, target, managerBinder, onChanged);
                        } else {
                            confirmUnbind(activity, target, managerBinder, onChanged);
                        }
                    })
                    .setNegativeButton(android.R.string.cancel, null)
                    .show();
        } else {
            confirmUnbind(activity, target, null, onChanged);
        }
    }

    private static void confirmUnbind(Activity activity,
                                      ApolloRouteStore.Profile target,
                                      ComputerManagerService.ComputerManagerBinder managerBinder,
                                      Runnable onChanged) {
        new AlertDialog.Builder(activity)
                .setMessage(activity.getString(R.string.audesk_unbind_confirm, target.hostName))
                .setPositiveButton(android.R.string.ok, (d2, w2) ->
                        unbindHost(activity, target, managerBinder, onChanged))
                .setNegativeButton(android.R.string.cancel, null)
                .show();
    }

    private static void unbindHost(Activity activity, ApolloRouteStore.Profile profile,
                                   ComputerManagerService.ComputerManagerBinder binder, Runnable onChanged) {
        if (binder != null) {
            binder.removeAuDeskBinding(profile);
            Toast.makeText(activity, activity.getString(R.string.audesk_unbound_toast, profile.hostName),
                    Toast.LENGTH_SHORT).show();
            if (onChanged != null) onChanged.run();
            return;
        }

        // Settings does not keep a ComputerManagerService connection open.
        Context app = activity.getApplicationContext();
        Intent intent = new Intent(app, ComputerManagerService.class);
        app.bindService(intent, new ServiceConnection() {
            @Override
            public void onServiceConnected(ComponentName name, IBinder service) {
                try {
                    unbindHost(activity, profile, (ComputerManagerService.ComputerManagerBinder) service, onChanged);
                } finally {
                    app.unbindService(this);
                }
            }

            @Override
            public void onServiceDisconnected(ComponentName name) {
                app.unbindService(this);
            }
        }, Context.BIND_AUTO_CREATE);
    }

    private static void retryAddInBackground(Activity activity,
                                             ApolloRouteStore.Profile profile,
                                             ComputerManagerService.ComputerManagerBinder managerBinder,
                                             Runnable onChanged) {
        if (activity == null || activity.isFinishing() || managerBinder == null) return;
        ProgressDialog progress = new ProgressDialog(activity);
        progress.setMessage(activity.getString(R.string.apollo_route_progress_preparing));
        progress.setCancelable(false);
        progress.show();

        Context appCtx = activity.getApplicationContext();
        new Thread(() -> {
            boolean ok = false;
            try {
                LimelightCryptoProvider crypto = PlatformBinding.getCryptoProvider(appCtx);
                ok = tryAddBoundHost(profile, appCtx, crypto, managerBinder);
            } catch (Exception e) {
                LimeLog.warning("Retry add AuDesk host failed: " + e.getMessage());
            }
            final boolean added = ok;
            activity.runOnUiThread(() -> {
                if (progress.isShowing()) {
                    try {
                        progress.dismiss();
                    } catch (IllegalArgumentException ignored) {}
                }
                Toast.makeText(activity,
                        activity.getString(added ? R.string.audesk_retry_add_ok : R.string.audesk_retry_add_fail,
                                profile.hostName),
                        Toast.LENGTH_LONG).show();
                if (added && onChanged != null) onChanged.run();
            });
        }, "AuDeskRetryAdd").start();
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
            confirmAndClaim(activity, contents.trim(), managerBinder, onChanged);
        }
        return true;
    }

    /**
     * Parses the pair URI offline and prompts the user to verify Server URL, Host Name, Host ID,
     * and Apollo Cert SHA-256 BEFORE making any signed network request (#11).
     * Also warns explicitly if an existing profile for that cert points to a different server.
     */
    public static void confirmAndClaim(Activity activity,
                                       String rawUri,
                                       ComputerManagerService.ComputerManagerBinder managerBinder,
                                       Runnable onChanged) {
        if (activity == null || activity.isFinishing()) return;
        ApolloRouteStore.init(activity);

        final ApolloRouteStore.PairInvite invite;
        try {
            invite = ApolloRouteStore.parsePairUri(rawUri);
        } catch (Exception e) {
            String err = e.getMessage() != null ? e.getMessage() : e.getClass().getSimpleName();
            Toast.makeText(activity, activity.getString(R.string.audesk_bind_failed, err), Toast.LENGTH_LONG).show();
            return;
        }

        StringBuilder msg = new StringBuilder(activity.getString(
                R.string.audesk_bind_confirm_msg,
                invite.hostName,
                invite.hostId,
                invite.serverUrl,
                formatCertFingerprint(invite.apolloCertSha256)
        ));

        ApolloRouteStore.Profile existing = ApolloRouteStore.findByCertSha256(invite.apolloCertSha256);
        if (existing != null && !existing.serverUrl.equalsIgnoreCase(invite.serverUrl)) {
            msg.append(activity.getString(R.string.audesk_bind_overwrite_warn, existing.serverUrl));
        }

        new AlertDialog.Builder(activity)
                .setTitle(R.string.audesk_bind_confirm_title)
                .setMessage(msg.toString())
                .setPositiveButton(R.string.audesk_bind_confirm_btn, (d, which) ->
                        claimInBackground(activity, rawUri, managerBinder, onChanged))
                .setNegativeButton(android.R.string.cancel, null)
                .show();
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
            boolean addedToPcList = false;
            String errorMsg = null;
            try {
                LimelightCryptoProvider crypto = PlatformBinding.getCryptoProvider(appCtx);
                bound = ApolloRouteStore.claimPairUri(appCtx, rawUri, deviceName, crypto);

                // Best-effort auto-add into Moonlight's PC database using exclusive INTERACTIVE lease (#01, #24).
                if (managerBinder != null) {
                    addedToPcList = tryAddBoundHost(bound, appCtx, crypto, managerBinder);
                }
            } catch (Exception e) {
                LimeLog.warning("AuDesk pair claim failed: " + e.getMessage());
                errorMsg = e.getMessage() != null ? e.getMessage() : e.getClass().getSimpleName();
            }

            final ApolloRouteStore.Profile finalProfile = bound;
            final boolean finalAdded = addedToPcList;
            final String finalErr = errorMsg;
            activity.runOnUiThread(() -> {
                if (progress.isShowing()) {
                    try {
                        progress.dismiss();
                    } catch (IllegalArgumentException ignored) {}
                }
                if (finalProfile != null) {
                    int msgRes;
                    if (finalAdded) {
                        msgRes = finalProfile.apolloPaired
                                ? R.string.audesk_bind_success
                                : R.string.audesk_bind_success_added;
                    } else {
                        msgRes = R.string.audesk_bind_success_pending;
                    }
                    Toast.makeText(activity,
                            activity.getString(msgRes, finalProfile.hostName),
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

    /**
     * Idempotently reconciles any bound AuDesk hosts whose PC-list registration was deferred
     * (e.g. bound from Settings or cold-start deep link before ComputerManagerService connected, #13).
     */
    public static void reconcilePendingHosts(Activity activity,
                                             ComputerManagerService.ComputerManagerBinder managerBinder,
                                             Runnable onAdded) {
        if (activity == null || managerBinder == null) return;
        ApolloRouteStore.init(activity);
        List<ApolloRouteStore.Profile> pending = ApolloRouteStore.listPendingPcAdds();
        if (pending.isEmpty()) return;
        if (!RECONCILING.compareAndSet(false, true)) return;

        Context appCtx = activity.getApplicationContext();
        new Thread(() -> {
            boolean anyAdded = false;
            try {
                LimelightCryptoProvider crypto = PlatformBinding.getCryptoProvider(appCtx);
                for (ApolloRouteStore.Profile p : ApolloRouteStore.listPendingPcAdds()) {
                    if (tryAddBoundHost(p, appCtx, crypto, managerBinder)) {
                        anyAdded = true;
                    }
                }
            } catch (Exception e) {
                LimeLog.info("AuDesk pending host reconciliation skipped: " + e.getMessage());
            } finally {
                RECONCILING.set(false);
            }
            if (anyAdded && onAdded != null && !activity.isFinishing()) {
                activity.runOnUiThread(onAdded);
            }
        }, "AuDeskPendingReconcile").start();
    }

    private static boolean tryAddBoundHost(ApolloRouteStore.Profile profile,
                                           Context appCtx,
                                           LimelightCryptoProvider crypto,
                                           ComputerManagerService.ComputerManagerBinder managerBinder) {
        try (AuDeskBridgeManager.Lease lease = AuDeskBridgeManager.acquire(
                profile, crypto, AuDeskBridgeManager.Priority.INTERACTIVE, false, null)) {
            if (lease == null) {
                return false;
            }
            ComputerDetails added = managerBinder.addAuDeskComputerBlocking(lease.address, lease.isBridged(), profile.apolloCertSha256);
            if (added == null || added.uuid == null) {
                return false;
            }
            // Only mark Apollo paired if we have an already-pinned serverCert matching the QR fingerprint (#12).
            if (added.pairState == PairingManager.PairState.PAIRED && added.serverCert != null) {
                try {
                    String actualFp = ApolloRouteStore.certificateSha256(added.serverCert);
                    if (profile.apolloCertSha256.equalsIgnoreCase(actualFp)) {
                        ApolloRouteStore.markApolloPaired(appCtx, profile.apolloCertSha256, added.uuid);
                    }
                } catch (Exception ignored) {
                }
            }
            return true;
        } catch (Exception e) {
            LimeLog.info("Auto-add bound AuDesk host skipped: " + e.getMessage());
            return false;
        }
    }

    private static String formatCertFingerprint(String hex64) {
        if (hex64 == null || hex64.length() != 64) return hex64 == null ? "" : hex64;
        return hex64.substring(0, 16) + " " + hex64.substring(16, 32) + "\n" +
                hex64.substring(32, 48) + " " + hex64.substring(48, 64);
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
