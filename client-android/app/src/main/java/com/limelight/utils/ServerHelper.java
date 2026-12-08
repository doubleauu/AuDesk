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
import com.limelight.nvstream.ApolloRouteSelector;
import com.limelight.nvstream.ApolloRouteSelector.RouteMode;
import com.limelight.nvstream.ApolloRouteSelector.RouteStep;
import com.limelight.nvstream.ApolloRouteStore;
import com.limelight.nvstream.ApolloP2P;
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
                computer.activeAddress, computer.httpsPort, computer.portOffset,
                computer.viaAuDeskRelay && computer.activeAddress != null ?
                        computer.activeAddress.port - computer.portOffset : 0,
                computer.activeAuDeskRoute);
    }

    private static Intent createStartIntent(Activity parent, NvApp app, ComputerDetails computer,
                                            String uniqueId, boolean withVDisplay,
                                            ComputerDetails.AddressTuple address, int httpsPort, int portOffset, int apolloHttpPort,
                                            RouteStep selectedRoute) {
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
        gameIntent.putExtra(Game.EXTRA_PORT_OFFSET, portOffset);
        gameIntent.putExtra(Game.EXTRA_APOLLO_HTTP_PORT, apolloHttpPort);
        if (selectedRoute != null) {
            gameIntent.putExtra(Game.EXTRA_AUDESK_STREAM_ROUTE, selectedRoute.name());
        }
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
                ApolloRouteStore.findForComputer(computer) == null;
        if (!ApolloRouteSelector.appliesTo(computer.serverCert)) {
            if (originalRouteAvailable) {
                parent.startActivity(createStartIntent(parent, app, computer, uniqueId, withVDisplay,
                        computer.activeAddress, computer.httpsPort, 0, 0, null));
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
            ApolloP2P.Failure.Reason failureReason = null;
            try {
                selected = ApolloRouteSelector.select(PlatformBinding.getCryptoProvider(applicationContext),
                        target.serverCert, uniqueId, target.uuid, routeMode, routeFallback, progress, cancelHandle);
            } catch (ApolloP2P.Failure error) {
                selected = null;
                failureReason = error.reason;
            } catch (RuntimeException error) {
                LimeLog.warning("Apollo route preparation failed: " + error.getClass().getSimpleName());
                selected = null;
            }
            ApolloRouteSelector.Selection route = selected;
            ApolloP2P.Failure.Reason p2pFailure = failureReason;
            parent.runOnUiThread(() -> {
                boolean current = removePendingRouteLaunch(parent, launch);
                boolean showing = dialog.isShowing();
                if (current && showing) dismissDialogSafely(dialog);
                if (!current || !showing || cancelHandle.isCancelled() ||
                        parent.isFinishing() || parent.isDestroyed() || (parent instanceof LifecycleOwner &&
                        !((LifecycleOwner) parent).getLifecycle().getCurrentState()
                                .isAtLeast(Lifecycle.State.RESUMED))) {
                    if (route != null && route.bridge != null) route.bridge.close();
                    notifyDone.run();
                    return;
                }
                if (route == null && !canFallbackToOriginalAddress(routeMode, routeFallback, originalRouteAvailable)) {
                    String message = p2pFailure != null ? parent.getString(p2pFailureLabel(p2pFailure))
                            : routeMode != RouteMode.AUTO && (!routeFallback || routeMode == RouteMode.DIRECT)
                            ? parent.getString(R.string.apollo_route_preferred_failed,
                                    parent.getString(routeStepLabel(RouteStep.valueOf(routeMode.name()))))
                            : parent.getString(R.string.pair_pc_offline);
                    Toast.makeText(parent, message, Toast.LENGTH_SHORT).show();
                    notifyDone.run();
                    return;
                }
                ComputerDetails.AddressTuple address = route != null ? route.address : target.activeAddress;
                int httpsPort = route != null ? route.httpsPort : target.httpsPort;
                String description = parent.getString(route == null
                        ? R.string.apollo_route_original_address : routeStepLabel(route.step));
                Toast.makeText(parent, parent.getString(R.string.apollo_route_connected_toast, description),
                        Toast.LENGTH_SHORT).show();
                int offset = route == null ? 0 : route.portOffset;
                Intent intent = createStartIntent(parent, app, target, uniqueId, withVDisplay,
                        address, httpsPort, offset, route == null ? 0 : address.port - offset,
                        route == null ? null : route.step);
                String p2pTicket = route != null && route.bridge != null ? route.bridge.park() : null;
                if (p2pTicket != null) {
                    attachGameTicket(intent, Game.EXTRA_AUDESK_P2P_TICKET, p2pTicket);
                }
                PreferenceConfiguration launchPrefs = PreferenceConfiguration.readPreferences(parent);
                String lanTicket = attachLanTicketIfEnabled(
                        intent,
                        route != null ? route.lanHandoff : null,
                        launchPrefs.experimentalVirtualCursor);
                try {
                    parent.startActivity(intent);
                } catch (RuntimeException failure) {
                    ApolloP2P.take(p2pTicket);
                    if (route != null && route.bridge != null) route.bridge.close();
                    if (lanTicket != null) com.limelight.nvstream.AuDeskLanCursorHandoff.take(lanTicket);
                    throw failure;
                }
                notifyDone.run();
            });
        }, "Apollo route preparation");
        cancelHandle.attachThread(worker);
        worker.start();
    }

    /**
     * Parks the LAN cursor handoff ticket ONLY when experimentalVirtualCursor is enabled,
     * and attaches it to the inner Game intent if wrapped in ExternalDisplayControlActivity.
     */
    public static String attachLanTicketIfEnabled(Intent startIntent,
                                                  com.limelight.nvstream.AuDeskLanCursorHandoff handoff,
                                                  boolean experimentalVirtualCursor) {
        if (startIntent == null || handoff == null || !experimentalVirtualCursor) {
            return null;
        }
        String ticket = handoff.park();
        attachGameTicket(startIntent, Game.EXTRA_AUDESK_LAN_TICKET, ticket);
        return ticket;
    }

    public static void attachGameTicket(Intent startIntent, String key, String ticket) {
        Intent inner = startIntent.getParcelableExtra(ExternalDisplayControlActivity.EXTRA_LAUNCH_INTENT);
        (inner != null ? inner : startIntent).putExtra(key, ticket);
        if (inner != null) {
            startIntent.putExtra(ExternalDisplayControlActivity.EXTRA_LAUNCH_INTENT, inner);
        }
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
        return originalRouteAvailable && (mode == RouteMode.AUTO || mode != RouteMode.DIRECT && fallback);
    }

    private static int routeStepLabel(RouteStep step) {
        switch (step) {
            case DIRECT: return R.string.apollo_route_step_direct;
            case P2P: return R.string.apollo_route_step_p2p;
            case RELAY_IPV6: return R.string.apollo_route_step_relay_ipv6;
            case RELAY_IPV4: return R.string.apollo_route_step_relay_ipv4;
            default: throw new AssertionError(step);
        }
    }

    private static int p2pFailureLabel(ApolloP2P.Failure.Reason reason) {
        switch (reason) {
            case HOST_UNAVAILABLE: return R.string.apollo_p2p_host_unavailable;
            case CLIENT_UNAVAILABLE: return R.string.apollo_p2p_client_unavailable;
            case TIMEOUT: return R.string.apollo_p2p_timeout;
            default: return R.string.apollo_p2p_failed;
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
                NvHTTP http;
                if (auDeskProfile != null) {
                    http = ApolloRouteSelector.openControl(auDeskProfile, crypto,
                            computer.serverCert, uniqueId, computer.uuid);
                } else {
                    if (computer.activeAddress == null) throw new IOException("No active address for " + computer.name);
                    http = new NvHTTP(computer.activeAddress, computer.httpsPort, uniqueId, computer.serverCert, crypto);
                }
                boolean quitOk = http.quitApp();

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
