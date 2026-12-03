package com.limelight.utils;

import android.app.Activity;
import android.app.ProgressDialog;
import android.content.Context;
import android.content.Intent;
import android.hardware.display.DisplayManager;
import android.os.Build;
import android.view.Display;
import android.widget.Toast;

import androidx.annotation.MainThread;
import androidx.annotation.RequiresApi;
import androidx.lifecycle.Lifecycle;
import androidx.lifecycle.LifecycleOwner;

import com.limelight.AppView;
import com.limelight.Game;
import com.limelight.LimeLog;
import com.limelight.R;
import com.limelight.ShortcutTrampoline;
import com.limelight.binding.PlatformBinding;
import com.limelight.computers.ComputerManagerService;
import com.limelight.nvstream.ApolloIceRoute;
import com.limelight.nvstream.ApolloRouteSelector;
import com.limelight.nvstream.ApolloRouteSelector.RouteMode;
import com.limelight.nvstream.ApolloRouteSelector.RouteStep;
import com.limelight.nvstream.ApolloRouteStore;
import com.limelight.nvstream.AuDeskBridgeManager;
import com.limelight.nvstream.http.ComputerDetails;
import com.limelight.nvstream.http.HostHttpResponseException;
import com.limelight.nvstream.http.LimelightCryptoProvider;
import com.limelight.nvstream.http.NvApp;
import com.limelight.nvstream.http.NvHTTP;
import com.limelight.nvstream.jni.MoonBridge;
import com.limelight.preferences.PreferenceConfiguration;

import org.xmlpull.v1.XmlPullParserException;

import java.io.FileNotFoundException;
import java.io.IOException;
import java.net.UnknownHostException;
import java.security.cert.CertificateEncodingException;
import java.util.ArrayList;
import java.util.WeakHashMap;

public class ServerHelper {
    public static final String CONNECTION_TEST_SERVER = "android.conntest.moonlight-stream.org";
    private static final WeakHashMap<Activity, PendingRouteLaunch> pendingRouteLaunches = new WeakHashMap<>();

    private static final class PendingRouteLaunch {
        final ApolloRouteSelector.CancelHandle cancelHandle = new ApolloRouteSelector.CancelHandle();
        final ProgressDialog dialog;

        PendingRouteLaunch(Activity parent) {
            dialog = new ProgressDialog(parent);
            dialog.setTitle(R.string.apollo_route_progress_title);
            dialog.setMessage(parent.getString(R.string.apollo_route_progress_preparing));
            dialog.setIndeterminate(true);
            dialog.setCancelable(true);
            dialog.setCanceledOnTouchOutside(false);
        }
    }

    public static ComputerDetails.AddressTuple getCurrentAddressFromComputer(ComputerDetails computer) throws IOException {
        if (computer.activeAddress == null) {
            throw new IOException("No active address for "+computer.name);
        }
        return computer.activeAddress;
    }

    public static Intent createPcShortcutIntent(Activity parent, ComputerDetails computer) {
        Intent i = new Intent(parent, ShortcutTrampoline.class);
        i.putExtra(AppView.NAME_EXTRA, computer.name);
        i.putExtra(AppView.UUID_EXTRA, computer.uuid);
        i.setAction(Intent.ACTION_DEFAULT);
        return i;
    }

    public static Intent createAppShortcutIntent(Activity parent, ComputerDetails computer, NvApp app) {
        Intent i = new Intent(parent, ShortcutTrampoline.class);
        i.putExtra(AppView.NAME_EXTRA, computer.name);
        i.putExtra(AppView.UUID_EXTRA, computer.uuid);
        i.putExtra(Game.EXTRA_APP_NAME, app.getAppName());
        i.putExtra(Game.EXTRA_APP_UUID, app.getAppUUID());
        i.putExtra(Game.EXTRA_APP_ID, ""+app.getAppId());
        i.putExtra(Game.EXTRA_APP_HDR, app.isHdrSupported());
        i.setAction(Intent.ACTION_DEFAULT);
        return i;
    }
    public static Display getActiveDisplay(Context context, PreferenceConfiguration prefs) {
        Display secondary = getSecondaryDisplay(context);
        if (secondary != null && (prefs.enableFullExDisplay)) {
            return secondary;
        } else {
            return ((DisplayManager) context.getSystemService(Context.DISPLAY_SERVICE)).getDisplay(Display.DEFAULT_DISPLAY);
        }
    }

    public static Display getSecondaryDisplay(Context context) {
        DisplayManager displayManager = (DisplayManager) context.getSystemService(Context.DISPLAY_SERVICE);
        Display display = null;
        Display[] displays = displayManager.getDisplays();
        int mainDisplayId = Display.DEFAULT_DISPLAY;
        int secondaryDisplayId = -1;
        for (Display displayVariant : displays) {
            LimeLog.info(displayVariant.toString());
            if (displayVariant.getDisplayId() != mainDisplayId) {
                secondaryDisplayId = displayVariant.getDisplayId();
                break;
            }
        }

        if (secondaryDisplayId != -1) {
            display = displayManager.getDisplay(secondaryDisplayId);
        }
        return display;
    }

    public static Intent createStartIntent(Activity parent, NvApp app, ComputerDetails computer,
                                           ComputerManagerService.ComputerManagerBinder managerBinder,
                                           boolean withVDisplay) {
        return createStartIntent(parent, app, computer, managerBinder.getUniqueId(), withVDisplay,
                computer.activeAddress, computer.httpsPort, null);
    }

    private static Intent createStartIntent(Activity parent, NvApp app, ComputerDetails computer,
                                            String uniqueId, boolean withVDisplay,
                                            ComputerDetails.AddressTuple address, int httpsPort, String iceTicket) {
        Intent gameIntent = null;
        PreferenceConfiguration prefConfig = PreferenceConfiguration.readPreferences(parent);
        // Try to add secondary DisplayContext if supported and connected
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O && prefConfig.enableFullExDisplay && getSecondaryDisplay(parent) != null) {
            Context displayContext = parent.createDisplayContext(getSecondaryDisplay(parent)); // use secondary display
            gameIntent = new Intent(displayContext, Game.class);
            gameIntent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
        }
        if (address == null) {
            throw new IllegalStateException("Cannot start Game without a resolved host address");
        }
        if(gameIntent == null) gameIntent = new Intent(parent, Game.class);
        gameIntent.putExtra(Game.EXTRA_HOST, address.address);
        if (iceTicket != null) gameIntent.putExtra(Game.EXTRA_ICE_TICKET, iceTicket);
        gameIntent.putExtra(Game.EXTRA_PORT, address.port);
        gameIntent.putExtra(Game.EXTRA_HTTPS_PORT, httpsPort);
        gameIntent.putExtra(Game.EXTRA_APP_NAME, app.getAppName());
        gameIntent.putExtra(Game.EXTRA_APP_UUID, app.getAppUUID());
        gameIntent.putExtra(Game.EXTRA_APP_ID, app.getAppId());
        gameIntent.putExtra(Game.EXTRA_APP_HDR, app.isHdrSupported());
        gameIntent.putExtra(Game.EXTRA_UNIQUEID, uniqueId);
        gameIntent.putExtra(Game.EXTRA_PC_UUID, computer.uuid);
        gameIntent.putExtra(Game.EXTRA_PC_NAME, computer.name);
        gameIntent.putExtra(Game.EXTRA_VDISPLAY, withVDisplay);
        gameIntent.putExtra(Game.EXTRA_SERVER_COMMANDS, (ArrayList<String>) computer.serverCommands);

        try {
            if (computer.serverCert != null) {
                gameIntent.putExtra(Game.EXTRA_SERVER_CERT, computer.serverCert.getEncoded());
            }
        } catch (CertificateEncodingException e) {
            e.printStackTrace();
        }

        if (prefConfig.enableFullExDisplay) {
            Display secondaryDisplay = getSecondaryDisplay(parent);
            if (secondaryDisplay != null) {
                int secondaryDisplayId = secondaryDisplay.getDisplayId();
                gameIntent.putExtra(Game.EXTRA_DISPLAY_ID, secondaryDisplayId);
                Intent touchpadIntent = new Intent(parent, ExternalDisplayControlActivity.class);
                touchpadIntent.putExtra(ExternalDisplayControlActivity.EXTRA_LAUNCH_INTENT, gameIntent);
                return touchpadIntent;
            }
        }

        return gameIntent;
    }

    @MainThread
    @RequiresApi(api = Build.VERSION_CODES.O)
    public static void doStart(
            Activity parent,
            NvApp app,
            ComputerDetails computer,
            ComputerManagerService.ComputerManagerBinder managerBinder,
            boolean withVDisplay
    ) {
        doStart(parent, app, computer, managerBinder, withVDisplay, null);
    }

    @MainThread
    @RequiresApi(api = Build.VERSION_CODES.O)
    public static void doStart(
            Activity parent,
            NvApp app,
            ComputerDetails computer,
            ComputerManagerService.ComputerManagerBinder managerBinder,
            boolean withVDisplay,
            Runnable onComplete
    ) {
        doStartWithUniqueId(parent, app, computer, managerBinder.getUniqueId(), withVDisplay, onComplete);
    }

    @MainThread
    @RequiresApi(api = Build.VERSION_CODES.O)
    public static void doStartWithUniqueId(
            Activity parent,
            NvApp app,
            ComputerDetails computer,
            String uniqueId,
            boolean withVDisplay,
            Runnable onComplete
    ) {
        boolean originalRouteAvailable = computer.state != ComputerDetails.State.OFFLINE &&
                computer.activeAddress != null &&
                !computer.viaAuDeskBridge &&
                !AuDeskBridgeManager.isLoopbackAddress(computer.activeAddress);
        if (!ApolloRouteSelector.appliesTo(computer.serverCert)) {
            if (originalRouteAvailable) {
                parent.startActivity(createStartIntent(parent, app, computer, uniqueId, withVDisplay,
                        computer.activeAddress, computer.httpsPort, null));
            } else {
                Toast.makeText(parent, parent.getString(R.string.pair_pc_offline), Toast.LENGTH_SHORT).show();
            }
            if (onComplete != null) onComplete.run();
            return;
        }

        if (parent.isFinishing() || parent.isDestroyed()) {
            if (onComplete != null) onComplete.run();
            return;
        }
        PreferenceConfiguration prefConfig = PreferenceConfiguration.readPreferences(parent);
        RouteMode routeMode = RouteMode.fromPreference(prefConfig.apolloRouteMode);
        boolean routeFallback = prefConfig.apolloRouteFallback;
        // Capture the existing launch information instead of updating the saved computer.
        ComputerDetails target = new ComputerDetails(computer);
        Context applicationContext = parent.getApplicationContext();
        PendingRouteLaunch launch = new PendingRouteLaunch(parent);
        ProgressDialog dialog = launch.dialog;
        ApolloRouteSelector.CancelHandle cancelHandle = launch.cancelHandle;
        Runnable notifyDone = () -> {
            if (onComplete != null) onComplete.run();
        };
        dialog.setButton(ProgressDialog.BUTTON_NEGATIVE, parent.getText(android.R.string.cancel),
                (d, which) -> {
                    cancelLaunch(parent, launch);
                    notifyDone.run();
                });
        dialog.setOnCancelListener(ignored -> {
            cancelLaunch(parent, launch);
            notifyDone.run();
        });
        synchronized (pendingRouteLaunches) {
            if (pendingRouteLaunches.containsKey(parent)) return;
            pendingRouteLaunches.put(parent, launch);
        }
        try {
            dialog.show();
        } catch (RuntimeException error) {
            cancelLaunch(parent, launch);
            throw error;
        }

        ApolloRouteSelector.ProgressListener progress = (step, failedPrevious, stepIndex, totalSteps) ->
                parent.runOnUiThread(() -> {
                    if (!cancelHandle.isCancelled() && dialog.isShowing() &&
                            !parent.isFinishing() && !parent.isDestroyed()) {
                        String stepLabel = parent.getString(routeStepLabel(step));
                        dialog.setMessage(failedPrevious == null
                                ? parent.getString(R.string.apollo_route_progress_trying, stepLabel)
                                : parent.getString(R.string.apollo_route_progress_fallback,
                                        parent.getString(routeStepLabel(failedPrevious)), stepLabel));
                    }
                });

        Thread worker = new Thread(() -> {
            ApolloRouteSelector.Selection selected;
            try {
                selected = ApolloRouteSelector.select(PlatformBinding.getCryptoProvider(applicationContext),
                        target.serverCert, uniqueId, target.uuid, routeMode, routeFallback, progress, cancelHandle);
            } catch (RuntimeException error) {
                LimeLog.warning("Apollo route preparation failed: " + error.getClass().getSimpleName());
                selected = null;
            }
            ApolloRouteSelector.Selection route = selected;
            ApolloIceRoute bridge = route == null ? null : route.bridge;
            Runnable unregister = bridge == null ? () -> {} : cancelHandle.registerHook(bridge::close);
            parent.runOnUiThread(() -> {
                boolean current = removePendingRouteLaunch(parent, launch);
                boolean showing = dialog.isShowing();
                if (current && showing) dismissDialogSafely(dialog);
                unregister.run();
                if (!current || !showing || cancelHandle.isCancelled() ||
                        parent.isFinishing() || parent.isDestroyed() || (parent instanceof LifecycleOwner &&
                        !((LifecycleOwner) parent).getLifecycle().getCurrentState()
                                .isAtLeast(Lifecycle.State.RESUMED))) {
                    if (bridge != null) bridge.close();
                    notifyDone.run();
                    return;
                }
                if (route == null && !canFallbackToOriginalAddress(routeMode, routeFallback, originalRouteAvailable)) {
                    String message = routeMode != RouteMode.AUTO && !routeFallback
                            ? parent.getString(R.string.apollo_route_preferred_failed,
                                    parent.getString(routeStepLabel(RouteStep.valueOf(routeMode.name()))))
                            : parent.getString(R.string.pair_pc_offline);
                    Toast.makeText(parent, message, Toast.LENGTH_SHORT).show();
                    notifyDone.run();
                    return;
                }
                ComputerDetails.AddressTuple address = route != null ? route.address : target.activeAddress;
                int httpsPort = route != null ? route.httpsPort : target.httpsPort;
                String iceTicket = null;
                if (bridge != null) {
                    iceTicket = bridge.park();
                } else {
                    String description = parent.getString(route == null
                            ? R.string.apollo_route_original_address : routeStepLabel(route.step));
                    Toast.makeText(parent, parent.getString(R.string.apollo_route_connected_toast, description),
                            Toast.LENGTH_SHORT).show();
                }
                try {
                    parent.startActivity(createStartIntent(parent, app, target, uniqueId, withVDisplay,
                            address, httpsPort, iceTicket));
                    notifyDone.run();
                } catch (RuntimeException error) {
                    ApolloIceRoute parked = ApolloIceRoute.take(iceTicket);
                    if (parked != null) parked.close();
                    throw error;
                }
            });
        }, "Apollo route preparation");
        cancelHandle.attachThread(worker);
        worker.start();
    }

    @MainThread
    public static void cancelPendingRouteLaunch(Activity parent) {
        PendingRouteLaunch launch;
        synchronized (pendingRouteLaunches) {
            launch = pendingRouteLaunches.get(parent);
        }
        if (launch != null) cancelLaunch(parent, launch);
    }

    private static void cancelLaunch(Activity parent, PendingRouteLaunch launch) {
        if (!removePendingRouteLaunch(parent, launch)) return;
        launch.cancelHandle.cancel();
        dismissDialogSafely(launch.dialog);
    }

    private static void dismissDialogSafely(ProgressDialog dialog) {
        try {
            if (dialog.isShowing()) dialog.dismiss();
        } catch (IllegalArgumentException ignored) {
            // Activity window may already be detached during teardown.
        }
    }

    private static boolean removePendingRouteLaunch(Activity parent, PendingRouteLaunch launch) {
        synchronized (pendingRouteLaunches) {
            if (pendingRouteLaunches.get(parent) != launch) return false;
            pendingRouteLaunches.remove(parent);
            return true;
        }
    }

    public static boolean canFallbackToOriginalAddress(RouteMode mode, boolean fallback, boolean originalRouteAvailable) {
        return originalRouteAvailable && (mode == RouteMode.AUTO || fallback);
    }

    private static int routeStepLabel(RouteStep step) {
        switch (step) {
            case P2P: return R.string.apollo_route_step_p2p;
            case DIRECT: return R.string.apollo_route_step_direct;
            case RELAY_IPV6: return R.string.apollo_route_step_relay_ipv6;
            case RELAY_IPV4: return R.string.apollo_route_step_relay_ipv4;
            default: throw new AssertionError(step);
        }
    }

    public static void doNetworkTest(final Activity parent) {
        new Thread(new Runnable() {
            @Override
            public void run() {
                SpinnerDialog spinnerDialog = SpinnerDialog.displayDialog(parent,
                        parent.getResources().getString(R.string.nettest_title_waiting),
                        parent.getResources().getString(R.string.nettest_text_waiting),
                        false);

                int ret = MoonBridge.testClientConnectivity(CONNECTION_TEST_SERVER, 443, MoonBridge.ML_PORT_FLAG_ALL);
                spinnerDialog.dismiss();

                String dialogSummary;
                if (ret == MoonBridge.ML_TEST_RESULT_INCONCLUSIVE) {
                    dialogSummary = parent.getResources().getString(R.string.nettest_text_inconclusive);
                }
                else if (ret == 0) {
                    dialogSummary = parent.getResources().getString(R.string.nettest_text_success);
                }
                else {
                    dialogSummary = parent.getResources().getString(R.string.nettest_text_failure);
                    dialogSummary += MoonBridge.stringifyPortFlags(ret, "\n");
                }

                Dialog.displayDialog(parent,
                        parent.getResources().getString(R.string.nettest_title_done),
                        dialogSummary,
                        false);
            }
        }).start();
    }

    public static void doQuit(final Activity parent,
                              final NvHTTP httpConn,
                              final String appName,
                              final Runnable onComplete,
                              final Runnable onFail
    ) {
        parent.runOnUiThread(() -> Toast.makeText(parent, parent.getResources().getString(R.string.applist_quit_app) + " " + appName + "...", Toast.LENGTH_SHORT).show());
        new Thread(new Runnable() {
            @Override
            public void run() {
                String message;
                boolean failed = false;
                try {
                    if (httpConn.quitApp()) {
                        message = parent.getResources().getString(R.string.applist_quit_success) + " " + appName;
                    } else {
                        message = parent.getResources().getString(R.string.applist_quit_fail) + " " + appName;
                    }
                } catch (HostHttpResponseException e) {
                    failed = true;
                    if (e.getErrorCode() == 599) {
                        message = "This session wasn't started by this device," +
                                " so it cannot be quit. End streaming on the original " +
                                "device or the PC itself. (Error code: "+e.getErrorCode()+")";
                    }
                    else {
                        message = e.getMessage();
                    }
                } catch (UnknownHostException e) {
                    failed = true;
                    message = parent.getResources().getString(R.string.error_unknown_host);
                } catch (FileNotFoundException e) {
                    failed = true;
                    message = parent.getResources().getString(R.string.error_404);
                } catch (IOException | XmlPullParserException e) {
                    failed = true;
                    message = e.getMessage();
                    e.printStackTrace();
                } finally {
                    if (failed) {
                        if (onFail != null) {
                            onFail.run();
                        }
                    } else {
                        if (onComplete != null) {
                            onComplete.run();
                        }
                    }
                }

                final String toastMessage = message;
                parent.runOnUiThread(() -> Toast.makeText(parent, toastMessage, Toast.LENGTH_LONG).show());
            }
        }).start();

    }

    public static void doQuit(final Activity parent,
                              final ComputerDetails computer,
                              final NvApp app,
                              final ComputerManagerService.ComputerManagerBinder managerBinder,
                              final Runnable onComplete
    ) {
        final String appName = app.getAppName();
        final String uniqueId = managerBinder.getUniqueId();
        final Context appCtx = parent.getApplicationContext();
        parent.runOnUiThread(() -> Toast.makeText(parent,
                parent.getResources().getString(R.string.applist_quit_app) + " " + appName + "...",
                Toast.LENGTH_SHORT).show());

        new Thread(() -> {
            String message;
            boolean failed = false;
            try {
                LimelightCryptoProvider crypto = PlatformBinding.getCryptoProvider(appCtx);
                ApolloRouteStore.Profile auDeskProfile = ApolloRouteStore.findForComputer(computer);
                boolean quitOk = false;
                boolean executed = false;

                ComputerDetails.AddressTuple directAddress = computer.activeAddress;
                boolean hasDirectAddress = directAddress != null && !computer.viaAuDeskBridge &&
                        !AuDeskBridgeManager.isLoopbackAddress(directAddress);
                if (hasDirectAddress) {
                    try {
                        NvHTTP directHttp = new NvHTTP(directAddress, computer.httpsPort,
                                uniqueId, computer.serverCert, crypto);
                        quitOk = directHttp.quitApp();
                        executed = true;
                    } catch (IOException directErr) {
                        if (auDeskProfile == null) {
                            throw directErr;
                        }
                        LimeLog.info("Direct quitApp failed, falling back to AuDesk lease: " + directErr.getMessage());
                    }
                }

                if (!executed) {
                    if (auDeskProfile == null) {
                        throw new IOException("No active address for " + computer.name);
                    }
                    // Hold an INTERACTIVE AuDesk lease open across the entire quitApp HTTP exchange (#02).
                    try (AuDeskBridgeManager.Lease lease = AuDeskBridgeManager.acquire(
                            auDeskProfile, crypto, AuDeskBridgeManager.Priority.INTERACTIVE, false, null,
                            hasDirectAddress ? directAddress : null)) {
                        if (lease == null) {
                            throw new IOException("Unable to establish AuDesk tunnel to quit app");
                        }
                        NvHTTP tunnelHttp = new NvHTTP(lease.address, lease.httpsPort,
                                uniqueId, computer.serverCert, crypto);
                        quitOk = tunnelHttp.quitApp();
                    }
                }

                if (quitOk) {
                    message = parent.getResources().getString(R.string.applist_quit_success) + " " + appName;
                } else {
                    message = parent.getResources().getString(R.string.applist_quit_fail) + " " + appName;
                }
            } catch (HostHttpResponseException e) {
                failed = true;
                if (e.getErrorCode() == 599) {
                    message = "This session wasn't started by this device," +
                            " so it cannot be quit. End streaming on the original " +
                            "device or the PC itself. (Error code: " + e.getErrorCode() + ")";
                } else {
                    message = e.getMessage();
                }
            } catch (UnknownHostException e) {
                failed = true;
                message = parent.getResources().getString(R.string.error_unknown_host);
            } catch (FileNotFoundException e) {
                failed = true;
                message = parent.getResources().getString(R.string.error_404);
            } catch (IOException | XmlPullParserException e) {
                failed = true;
                message = e.getMessage();
                e.printStackTrace();
            } finally {
                if (onComplete != null) {
                    onComplete.run();
                }
            }

            final String toastMessage = message;
            parent.runOnUiThread(() -> Toast.makeText(parent, toastMessage, Toast.LENGTH_LONG).show());
        }, "AuDeskQuitApp").start();
    }
}
