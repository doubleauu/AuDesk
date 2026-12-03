package com.limelight.computers;

import java.io.IOException;
import java.io.OutputStream;
import java.io.StringReader;
import java.net.Inet4Address;
import java.net.InetAddress;
import java.net.UnknownHostException;
import java.security.cert.X509Certificate;
import java.util.HashSet;
import java.util.LinkedList;
import java.util.List;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.locks.Lock;
import java.util.concurrent.locks.ReentrantLock;
import java.util.function.Supplier;

import com.limelight.AppView;
import com.limelight.LimeLog;
import com.limelight.binding.PlatformBinding;
import com.limelight.discovery.DiscoveryService;
import com.limelight.grid.assets.DiskAssetLoader;
import com.limelight.grid.assets.NetworkAssetLoader;
import com.limelight.nvstream.NvConnection;
import com.limelight.nvstream.http.ComputerDetails;
import com.limelight.nvstream.http.LimelightCryptoProvider;
import com.limelight.nvstream.http.NvApp;
import com.limelight.nvstream.http.NvHTTP;
import com.limelight.nvstream.http.PairingManager;
import com.limelight.nvstream.mdns.MdnsComputer;
import com.limelight.nvstream.mdns.MdnsDiscoveryListener;
import com.limelight.utils.CacheHelper;
import com.limelight.utils.NetHelper;
import com.limelight.utils.ServerHelper;
import com.limelight.nvstream.ApolloIceRoute;
import com.limelight.nvstream.ApolloRouteSelector;
import com.limelight.nvstream.ApolloRouteStore;
import com.limelight.nvstream.AuDeskBridgeManager;

import android.app.Service;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.ServiceConnection;
import android.net.ConnectivityManager;
import android.net.Network;
import android.net.NetworkCapabilities;
import android.os.Binder;
import android.os.Build;
import android.os.IBinder;
import android.os.SystemClock;

import org.xmlpull.v1.XmlPullParserException;

public class ComputerManagerService extends Service {
    private static final int SERVERINFO_POLLING_PERIOD_MS = 1500;
    private static final int APPLIST_POLLING_PERIOD_MS = 30000;
    private static final int APPLIST_FAILED_POLLING_RETRY_MS = 2000;
    private static final int MDNS_QUERY_PERIOD_MS = 1000;
    private static final int OFFLINE_POLL_TRIES = 3;
    private static final int INITIAL_POLL_TRIES = 2;
    private static final int EMPTY_LIST_THRESHOLD = 3;
    private static final int POLL_DATA_TTL_MS = 30000;
    static final class PollResult {
        final ComputerDetails details;
        final String remoteCert;

        PollResult(ComputerDetails details, String remoteCert) {
            this.details = details;
            this.remoteCert = remoteCert;
        }

        PollResult(ComputerDetails details) {
            this(details, null);
        }
    }
    private static final PollResult POLL_DEFERRED_BUSY = new PollResult(null);

    private final ComputerManagerBinder binder = new ComputerManagerBinder();

    private ComputerDatabaseManager dbManager;
    private final AtomicInteger dbRefCount = new AtomicInteger(0);

    private IdentityManager idManager;
    private final LinkedList<PollingTuple> pollingTuples = new LinkedList<>();
    private volatile ComputerManagerListener listener;
    private final AtomicInteger activePolls = new AtomicInteger(0);
    private volatile boolean pollingActive;
    private final Lock defaultNetworkLock = new ReentrantLock();
    private final AtomicLong networkGeneration = new AtomicLong();
    // Serializes network resets with result commits and listener publication. No network I/O holds it.
    private final Object pollStateLock = new Object();

    private ConnectivityManager.NetworkCallback networkCallback;

    private DiscoveryService.DiscoveryBinder discoveryBinder;
    private final ServiceConnection discoveryServiceConnection = new ServiceConnection() {
        public void onServiceConnected(ComponentName className, IBinder binder) {
            synchronized (discoveryServiceConnection) {
                DiscoveryService.DiscoveryBinder privateBinder = ((DiscoveryService.DiscoveryBinder)binder);

                // Set us as the event listener
                privateBinder.setListener(createDiscoveryListener());

                // Signal a possible waiter that we're all setup
                discoveryBinder = privateBinder;
                discoveryServiceConnection.notifyAll();
            }
        }

        public void onServiceDisconnected(ComponentName className) {
            discoveryBinder = null;
        }
    };

    // The caller holds the tuple's network lock for existing computers.
    boolean runPoll(ComputerDetails details, boolean newPc, int offlineCount, long generation) throws InterruptedException {
        if (!getLocalDatabaseReference()) {
            return false;
        }

        activePolls.incrementAndGet();
        try {
            ComputerDetails candidate;
            synchronized (pollStateLock) {
                candidate = new ComputerDetails(details);
            }
            PollResult result = parallelPollPc(candidate);
            if (result == POLL_DEFERRED_BUSY) return true;
            if (result == null) {
                int pollTriesBeforeOffline = candidate.state == ComputerDetails.State.UNKNOWN ?
                        INITIAL_POLL_TRIES : OFFLINE_POLL_TRIES;
                if (!newPc && offlineCount < pollTriesBeforeOffline) {
                    return false;
                }
                candidate.state = ComputerDetails.State.OFFLINE;
            } else {
                candidate.update(result.details);
                if (newPc && candidate.remoteAddress == null && candidate.activeAddress != null &&
                        !AuDeskBridgeManager.isLoopbackAddress(candidate.activeAddress) &&
                        dbManager.getComputerByUUID(candidate.uuid) == null) {
                    try {
                        if (InetAddress.getByName(candidate.activeAddress.address).isSiteLocalAddress()) {
                            populateExternalAddress(candidate);
                        }
                    } catch (UnknownHostException ignored) {}
                }
            }
            synchronized (pollStateLock) {
                if (networkGeneration.get() != generation || Thread.currentThread().isInterrupted()) return false;
                candidate.rawAppList = details.rawAppList;
                candidate.boxArtRevision = details.boxArtRevision;
                if (candidate.state == ComputerDetails.State.ONLINE) {
                    ComputerDetails saved = dbManager.getComputerByUUID(candidate.uuid);
                    if (!newPc && saved == null) return false;
                    // Merge partial discoveries with any saved addresses before persisting.
                    if (saved != null) {
                        saved.update(candidate);
                        dbManager.updateComputer(saved);
                    } else {
                        dbManager.updateComputer(candidate);
                    }
                    ApolloRouteStore.refreshSandboxHostName(ApolloRouteStore.findByCert(candidate.serverCert), candidate);
                    if (result != null) AuDeskBridgeManager.recordRemoteOnline(result.remoteCert, candidate);
                }
                details.update(candidate);
                if (!newPc) publishSnapshot(details);
                return true;
            }
        } finally {
            activePolls.decrementAndGet();
            releaseLocalDatabaseReference();
        }
    }

    private void publishSnapshot(ComputerDetails details) {
        ComputerManagerListener current = listener;
        if (current != null) {
            current.notifyComputerUpdated(new ComputerDetails(details));
        }
    }

    private Thread createPollingThread(final PollingTuple tuple) {
        Thread t = new Thread() {
            @Override
            public void run() {

                int offlineCount = 0;
                while (!isInterrupted() && pollingActive && tuple.thread == this) {
                    try {
                        // Only allow one request to the machine at a time
                        synchronized (tuple.networkLock) {
                            long generation = networkGeneration.get();
                            boolean applied = runPoll(tuple.computer, false, offlineCount, generation);
                            synchronized (pollStateLock) {
                                if (networkGeneration.get() != generation) {
                                    offlineCount = 0;
                                } else if (!applied) {
                                    LimeLog.warning(tuple.computer.name + " is offline (try " + offlineCount + ")");
                                    offlineCount++;
                                } else {
                                    tuple.lastSuccessfulPollMs = SystemClock.elapsedRealtime();
                                    offlineCount = 0;
                                }
                            }
                        }

                        // Wait until the next polling interval
                        Thread.sleep(SERVERINFO_POLLING_PERIOD_MS);
                    } catch (InterruptedException e) {
                        break;
                    }
                }
            }
        };
        t.setName("Polling thread for " + tuple.computer.name);
        return t;
    }

    public class ComputerManagerBinder extends Binder {
        public void startPolling(ComputerManagerListener listener) {
            // Polling is active
            pollingActive = true;

            // Set the listener
            ComputerManagerService.this.listener = listener;

            // Start mDNS autodiscovery too
            discoveryBinder.startDiscovery(MDNS_QUERY_PERIOD_MS);

            synchronized (pollStateLock) {
                for (PollingTuple tuple : snapshotTuples()) {
                    // Enforce the poll data TTL
                    if (SystemClock.elapsedRealtime() - tuple.lastSuccessfulPollMs > POLL_DATA_TTL_MS) {
                        LimeLog.info("Timing out polled state for "+tuple.computer.name);
                        tuple.computer.state = ComputerDetails.State.UNKNOWN;
                    }

                    // Report this computer initially
                    publishSnapshot(tuple.computer);

                    // This polling thread might already be there
                    synchronized (pollingTuples) {
                        startPollingThreadLocked(tuple);
                    }
                }
            }
        }

        public void waitForReady() {
            synchronized (discoveryServiceConnection) {
                try {
                    while (discoveryBinder == null) {
                        // Wait for the bind notification
                        discoveryServiceConnection.wait(1000);
                    }
                } catch (InterruptedException e) {
                    e.printStackTrace();

                    // InterruptedException clears the thread's interrupt status. Since we can't
                    // handle that here, we will re-interrupt the thread to set the interrupt
                    // status back to true.
                    Thread.currentThread().interrupt();
                }
            }
        }

        public void waitForPollingStopped() {
            while (activePolls.get() != 0) {
                try {
                    Thread.sleep(250);
                } catch (InterruptedException e) {
                    e.printStackTrace();

                    // InterruptedException clears the thread's interrupt status. Since we can't
                    // handle that here, we will re-interrupt the thread to set the interrupt
                    // status back to true.
                    Thread.currentThread().interrupt();
                }
            }
        }

        public boolean addComputerBlocking(ComputerDetails fakeDetails) throws InterruptedException {
            return ComputerManagerService.this.addComputerBlocking(fakeDetails);
        }

        /**
         * Adds or refreshes an AuDesk-bound host over an already-established lease address.
         * Never stores 127.0.0.1 as a persistent manual/active address when bridged (#01, #02).
         */
        public ComputerDetails addAuDeskComputerBlocking(ComputerDetails.AddressTuple probeAddr, boolean isBridged) {
            return addAuDeskComputerBlocking(probeAddr, isBridged, null);
        }

        public ComputerDetails addAuDeskComputerBlocking(ComputerDetails.AddressTuple probeAddr, boolean isBridged,
                                                         String certSha256) {
            return ComputerManagerService.this.addAuDeskComputerBlocking(probeAddr, isBridged, certSha256);
        }

        public boolean commitPairedComputer(String uuid, X509Certificate serverCert, NvHTTP http,
                                            ComputerDetails.AddressTuple address, int httpsPort, boolean bridged) {
            return ComputerManagerService.this.commitPairedComputer(uuid, serverCert, http, address, httpsPort, bridged);
        }

        public void removeComputer(ComputerDetails computer) {
            ComputerManagerService.this.removeComputer(computer);
        }

        public void removeAuDeskBinding(ApolloRouteStore.Profile profile) {
            ComputerManagerService.this.removeAuDeskBinding(profile);
        }

        public void stopPolling() {
            // Just call the unbind handler to cleanup
            ComputerManagerService.this.onUnbind(null);
        }

        public ApplistPoller createAppListPoller(ComputerDetails computer) {
            return new ApplistPoller(computer);
        }

        public String getUniqueId() {
            return idManager.getUniqueId();
        }

        public ComputerDetails getComputer(String uuid) {
            synchronized (pollingTuples) {
                for (PollingTuple tuple : pollingTuples) {
                    if (uuid.equals(tuple.computer.uuid)) {
                        return tuple.computer;
                    }
                }
            }

            return null;
        }

        public void invalidateStateForComputer(String uuid) {
            PollingTuple target = findTuple(uuid);
            if (target != null) {
                synchronized (target.networkLock) {
                    synchronized (pollStateLock) {
                        target.computer.state = ComputerDetails.State.UNKNOWN;
                        ApolloRouteStore.Profile p = ApolloRouteStore.findForComputer(target.computer);
                        if (p != null) {
                            AuDeskBridgeManager.invalidateOnlineCache(p.apolloCertSha256);
                        }
                    }
                }
            }
        }
    }

    @Override
    public boolean onUnbind(Intent intent) {
        if (discoveryBinder != null) {
            // Stop mDNS autodiscovery
            discoveryBinder.stopDiscovery();
        }

        // Stop polling
        pollingActive = false;
        synchronized (pollingTuples) {
            for (PollingTuple tuple : pollingTuples) {
                if (tuple.thread != null) {
                    // Interrupt and remove the thread
                    tuple.thread.interrupt();
                    tuple.thread = null;
                }
            }
        }

        // Remove the listener
        listener = null;

        return false;
    }

    private void populateExternalAddress(ComputerDetails details) {
        boolean boundToNetwork = false;
        boolean activeNetworkIsVpn = NetHelper.isActiveNetworkVpn(this);
        ConnectivityManager connMgr = (ConnectivityManager) getSystemService(Context.CONNECTIVITY_SERVICE);

        // Check if we're currently connected to a VPN which may send our
        // STUN request from an unexpected interface
        if (activeNetworkIsVpn) {
            // Acquire the default network lock since we could be changing global process state
            defaultNetworkLock.lock();

            // On Lollipop or later, we can bind our process to the underlying interface
            // to ensure our STUN request goes out on that interface or not at all (which is
            // preferable to getting a VPN endpoint address back).
            Network[] networks = connMgr.getAllNetworks();
            for (Network net : networks) {
                NetworkCapabilities netCaps = connMgr.getNetworkCapabilities(net);
                if (netCaps != null) {
                    if (!netCaps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) &&
                            !netCaps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) {
                        // This network looks like an underlying multicast-capable transport,
                        // so let's guess that it's probably where our mDNS response came from.
                        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M) {
                            if (connMgr.bindProcessToNetwork(net)) {
                                boundToNetwork = true;
                                break;
                            }
                        } else if (ConnectivityManager.setProcessDefaultNetwork(net)) {
                            boundToNetwork = true;
                            break;
                        }
                    }
                }
            }

            // Perform the STUN request if we're not on a VPN or if we bound to a network
            if (!activeNetworkIsVpn || boundToNetwork) {
                String stunResolvedAddress = NvConnection.findExternalAddressForMdns("stun.moonlight-stream.org", 3478);
                if (stunResolvedAddress != null) {
                    // We don't know for sure what the external port is, so we will have to guess.
                    // When we contact the PC (if we haven't already), it will update the port.
                    details.remoteAddress = new ComputerDetails.AddressTuple(stunResolvedAddress, details.guessExternalPort());
                }
            }

            // Unbind from the network
            if (boundToNetwork) {
                if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M) {
                    connMgr.bindProcessToNetwork(null);
                } else {
                    ConnectivityManager.setProcessDefaultNetwork(null);
                }
            }

            // Unlock the network state
            if (activeNetworkIsVpn) {
                defaultNetworkLock.unlock();
            }
        }
    }

    private MdnsDiscoveryListener createDiscoveryListener() {
        return new MdnsDiscoveryListener() {
            @Override
            public void notifyComputerAdded(MdnsComputer computer) {
                ComputerDetails details = new ComputerDetails();

                // Populate the computer template with mDNS info
                if (computer.getLocalAddress() != null) {
                    details.localAddress = new ComputerDetails.AddressTuple(computer.getLocalAddress().getHostAddress(), computer.getPort());

                    // Since we're on the same network, we can use STUN to find
                    // our WAN address, which is also very likely the WAN address
                    // of the PC. We can use this later to connect remotely.
                    if (computer.getLocalAddress() instanceof Inet4Address) {
                        populateExternalAddress(details);
                    }
                }
                if (computer.getIpv6Address() != null) {
                    details.ipv6Address = new ComputerDetails.AddressTuple(computer.getIpv6Address().getHostAddress(), computer.getPort());
                }

                try {
                    // Kick off a blocking serverinfo poll on this machine
                    if (!addComputerBlocking(details)) {
                        LimeLog.warning("Auto-discovered PC failed to respond: "+details);
                    }
                } catch (InterruptedException e) {
                    e.printStackTrace();

                    // InterruptedException clears the thread's interrupt status. Since we can't
                    // handle that here, we will re-interrupt the thread to set the interrupt
                    // status back to true.
                    Thread.currentThread().interrupt();
                }
            }

            @Override
            public void notifyDiscoveryFailure(Exception e) {
                LimeLog.severe("mDNS discovery failed");
                e.printStackTrace();
            }
        };
    }

    private List<PollingTuple> snapshotTuples() {
        synchronized (pollingTuples) {
            return new LinkedList<>(pollingTuples);
        }
    }

    private PollingTuple findTuple(String uuid) {
        synchronized (pollingTuples) {
            for (PollingTuple tuple : pollingTuples) {
                if (uuid.equals(tuple.computer.uuid)) return tuple;
            }
            return null;
        }
    }

    private void startPollingThreadLocked(PollingTuple tuple) {
        if (pollingActive && tuple.thread == null) {
            tuple.thread = createPollingThread(tuple);
            tuple.thread.start();
        }
    }

    private ComputerDetails saveAndPublishTuple(String uuid, long generation, boolean notify,
                                                Supplier<ComputerDetails> prepare) {
        PollingTuple existing;
        synchronized (pollStateLock) {
            if (networkGeneration.get() != generation) return null;
            existing = findTuple(uuid);
            if (existing == null) {
                ComputerDetails details = prepare.get();
                if (details == null) return null;
                PollingTuple created = new PollingTuple(new ComputerDetails(details), null);
                synchronized (pollingTuples) {
                    pollingTuples.add(created);
                    startPollingThreadLocked(created);
                }
                if (notify) publishSnapshot(created.computer);
                return details;
            }
        }

        // Drop the collection and state locks before waiting for an in-flight poll.
        synchronized (existing.networkLock) {
            synchronized (pollStateLock) {
                if (networkGeneration.get() != generation || findTuple(uuid) != existing) return null;
                ComputerDetails details = prepare.get();
                if (details == null) return null;
                existing.computer.update(details);
                synchronized (pollingTuples) {
                    startPollingThreadLocked(existing);
                }
                if (notify) publishSnapshot(existing.computer);
                return new ComputerDetails(existing.computer);
            }
        }
    }

    public boolean addComputerBlocking(ComputerDetails fakeDetails) throws InterruptedException {
        // Block while we try to fill the details

        // We cannot use runPoll() here because it will attempt to persist the state of the machine
        // in the database, which would be bad because we don't have our pinned cert loaded yet.
        long generation = networkGeneration.get();
        PollResult first = parallelPollPc(new ComputerDetails(fakeDetails));
        if (first != null && first != POLL_DEFERRED_BUSY) {
            // See if we have record of this PC to pull its pinned cert
            synchronized (pollStateLock) {
                if (networkGeneration.get() != generation) return false;
                fakeDetails.update(first.details);
                PollingTuple tuple = findTuple(fakeDetails.uuid);
                if (tuple != null) fakeDetails.serverCert = tuple.computer.serverCert;
            }

            // Poll again, possibly with the pinned cert, to get accurate pairing information.
            // This will insert the host into the database too.
            if (!runPoll(fakeDetails, true, 0, generation)) return false;
        } else {
            return false;
        }

        // If the machine is reachable, it was successful
        if (fakeDetails.state == ComputerDetails.State.ONLINE) {
            LimeLog.info("New PC ("+fakeDetails.name+") is UUID "+fakeDetails.uuid);

            // Start a polling thread for this machine
            return saveAndPublishTuple(fakeDetails.uuid, generation, true, () -> fakeDetails) != null;
        }
        else {
            return false;
        }
    }

    public ComputerDetails addAuDeskComputerBlocking(ComputerDetails.AddressTuple probeAddr, boolean isBridged) {
        return addAuDeskComputerBlocking(probeAddr, isBridged, null);
    }

    private ComputerDetails addAuDeskComputerBlocking(ComputerDetails.AddressTuple probeAddr, boolean isBridged,
                                                      String certSha256) {
        if (probeAddr == null) return null;
        long generation = networkGeneration.get();
        ComputerDetails seed = new ComputerDetails();
        ComputerDetails polled = tryPollIp(seed, probeAddr);
        if (polled == null || polled.uuid == null) {
            return null;
        }

        // Preserve any already-pinned cert for this UUID and re-poll for accurate pairState.
        synchronized (pollStateLock) {
            PollingTuple tuple = findTuple(polled.uuid);
            if (tuple != null) {
                seed.uuid = tuple.computer.uuid;
                seed.serverCert = tuple.computer.serverCert;
            }
        }
        if (seed.serverCert != null) {
            ComputerDetails repolled = tryPollIp(seed, probeAddr);
            if (repolled != null) {
                polled = repolled;
            }
            polled.serverCert = seed.serverCert;
        }

        polled.state = ComputerDetails.State.ONLINE;
        if (isBridged || AuDeskBridgeManager.isLoopbackAddress(probeAddr)) {
            polled.viaAuDeskBridge = true;
            polled.activeAddress = null;
            polled.localAddress = null;
            polled.remoteAddress = null;
            polled.manualAddress = null;
        } else {
            polled.viaAuDeskBridge = false;
            polled.activeAddress = probeAddr;
            polled.manualAddress = probeAddr;
        }

        ComputerDetails result = polled;
        return saveAndPublishTuple(result.uuid, generation, true, () -> persistAuDeskComputer(result, certSha256));
    }

    private ComputerDetails persistAuDeskComputer(ComputerDetails polled, String certSha256) {
        // Pending reconciliation may finish after the user has removed the binding.
        if (certSha256 != null && ApolloRouteStore.findByCertSha256(certSha256) == null) return null;
        if (!getLocalDatabaseReference()) return null;
        try {
            ComputerDetails existing = dbManager.getComputerByUUID(polled.uuid);
            if (existing != null) {
                existing.update(polled);
                polled = existing;
            }
            if (!dbManager.updateComputer(polled)) {
                LimeLog.warning("Failed to persist AuDesk computer to SQLite DB: " + polled.uuid);
                return null;
            }
            if (certSha256 != null) {
                ApolloRouteStore.markPcAdded(this, certSha256, polled.uuid);
                if (polled.viaAuDeskBridge) AuDeskBridgeManager.recordRemoteOnline(certSha256, polled);
            }
            return polled;
        } finally {
            releaseLocalDatabaseReference();
        }
    }

    private boolean commitPairedComputer(String uuid, X509Certificate serverCert, NvHTTP http,
                                         ComputerDetails.AddressTuple address, int httpsPort, boolean bridged) {
        if (uuid == null || serverCert == null) return false;
        PollingTuple matched = findTuple(uuid);
        if (matched == null) return false;

        synchronized (matched.networkLock) {
            long generation = networkGeneration.get();
            // PairingManager has installed the new pin. The caller still owns the pairing route.
            ComputerDetails refreshed = readAuthenticatedServerInfo(http, uuid);
            synchronized (pollStateLock) {
                if (findTuple(uuid) != matched || !getLocalDatabaseReference()) return false;
                ComputerDetails candidate = new ComputerDetails(matched.computer);
                candidate.serverCert = serverCert;
                candidate.pairState = PairingManager.PairState.PAIRED;
                candidate.state = ComputerDetails.State.ONLINE;
                candidate.httpsServerInfoSynced = false;
                if (refreshed != null && networkGeneration.get() == generation) {
                    applyServerInfo(candidate, refreshed, address, httpsPort, bridged);
                } else {
                    candidate.viaAuDeskBridge = bridged;
                    candidate.activeAddress = bridged ? null : address;
                    candidate.httpsPort = httpsPort;
                }
                try {
                    ComputerDetails existing = dbManager.getComputerByUUID(uuid);
                    if (existing != null) {
                        existing.update(candidate);
                        candidate = existing;
                    }
                    if (!dbManager.updateComputer(candidate)) {
                        LimeLog.warning("Failed to persist paired serverCert to SQLite DB: " + uuid);
                        return false;
                    }
                    matched.computer.update(candidate);
                    matched.lastSuccessfulPollMs = SystemClock.elapsedRealtime();
                    ApolloRouteStore.Profile profile = ApolloRouteStore.findForComputer(candidate, false);
                    if (profile != null) {
                        ApolloRouteStore.markApolloPaired(this, profile.apolloCertSha256, uuid);
                        ApolloRouteStore.refreshSandboxHostName(profile, candidate);
                        if (bridged && candidate.httpsServerInfoSynced) {
                            AuDeskBridgeManager.recordRemoteOnline(profile.apolloCertSha256, candidate);
                        } else {
                            AuDeskBridgeManager.invalidateOnlineCache(profile.apolloCertSha256);
                        }
                    }
                    publishSnapshot(matched.computer);
                    return true;
                } finally {
                    releaseLocalDatabaseReference();
                }
            }
        }
    }

    public void removeComputer(ComputerDetails computer) {
        if (!getLocalDatabaseReference()) {
            return;
        }

        try {
            synchronized (pollStateLock) {
                PollingTuple tuple = findTuple(computer.uuid);
                ApolloRouteStore.Profile profile = ApolloRouteStore.findForComputer(
                        tuple == null ? computer : tuple.computer, false);
                if (profile == null && tuple != null) {
                    profile = ApolloRouteStore.findForComputer(computer, false);
                }
                if (profile != null) {
                    removeBindingLocked(profile);
                }
                deleteComputerLocked(computer, tuple);
            }
            deleteComputerAssets(computer.uuid);
        } finally {
            releaseLocalDatabaseReference();
        }
    }

    private void removeAuDeskBinding(ApolloRouteStore.Profile requested) {
        if (!getLocalDatabaseReference()) return;
        ComputerDetails removed = null;
        try {
            synchronized (pollStateLock) {
                ApolloRouteStore.Profile profile = ApolloRouteStore.findByCertSha256(requested.apolloCertSha256);
                if (profile == null || !profile.hostId.equals(requested.hostId) ||
                        !profile.serverUrl.equals(requested.serverUrl)) return;

                PollingTuple match = null;
                for (PollingTuple tuple : snapshotTuples()) {
                    ApolloRouteStore.Profile binding = ApolloRouteStore.findForComputer(tuple.computer, false);
                    if (binding != null && profile.apolloCertSha256.equals(binding.apolloCertSha256)) {
                        match = tuple;
                        break;
                    }
                }
                removeBindingLocked(profile);
                if (match != null) {
                    removed = match.computer;
                    deleteComputerLocked(removed, match);
                }
            }
            if (removed != null) deleteComputerAssets(removed.uuid);
        } finally {
            releaseLocalDatabaseReference();
        }
    }

    private void removeBindingLocked(ApolloRouteStore.Profile profile) {
        ApolloRouteStore.revokeSelfAsync(profile, PlatformBinding.getCryptoProvider(this));
        ApolloRouteStore.removeProfile(this, profile.apolloCertSha256);
        AuDeskBridgeManager.invalidateOnlineCache(profile.apolloCertSha256);
    }

    private void deleteComputerLocked(ComputerDetails computer, PollingTuple tuple) {
        dbManager.deleteComputer(computer);
        if (tuple == null) return;
        synchronized (pollingTuples) {
            if (tuple.thread != null) {
                tuple.thread.interrupt();
                tuple.thread = null;
            }
            pollingTuples.remove(tuple);
        }
    }

    private void deleteComputerAssets(String uuid) {
        new DiskAssetLoader(this).deleteAssetsForComputer(uuid);
        getSharedPreferences(AppView.HIDDEN_APPS_PREF_FILENAME, MODE_PRIVATE)
                .edit().remove(uuid).apply();
    }

    private boolean getLocalDatabaseReference() {
        if (dbRefCount.get() == 0) {
            return false;
        }

        dbRefCount.incrementAndGet();
        return true;
    }

    private void releaseLocalDatabaseReference() {
        if (dbRefCount.decrementAndGet() == 0) {
            dbManager.close();
        }
    }

    ComputerDetails tryPollIp(ComputerDetails details, ComputerDetails.AddressTuple address) {
        try {
            // If the current address's port number matches the active address's port number, we can also assume
            // the HTTPS port will also match. This assumption is currently safe because Sunshine sets all ports
            // as offsets from the base HTTP port and doesn't allow custom HttpsPort responses for WAN vs LAN.
            boolean portMatchesActiveAddress = details.state == ComputerDetails.State.ONLINE &&
                    details.activeAddress != null && address.port == details.activeAddress.port;

            NvHTTP http = new NvHTTP(address, portMatchesActiveAddress ? details.httpsPort : 0, idManager.getUniqueId(), details.serverCert,
                    PlatformBinding.getCryptoProvider(ComputerManagerService.this));

            // If this PC is currently online at this address, extend the timeouts to allow more time for the PC to respond.
            boolean isLikelyOnline = details.state == ComputerDetails.State.ONLINE && address.equals(details.activeAddress);

            ComputerDetails newDetails = http.getComputerDetails(isLikelyOnline);

            // Check if this is the PC we expected
            if (newDetails.uuid == null) {
                LimeLog.severe("Polling returned no UUID!");
                return null;
            }
            // details.uuid can be null on initial PC add
            else if (details.uuid != null && !details.uuid.equals(newDetails.uuid)) {
                // We got the wrong PC!
                LimeLog.info("Polling returned the wrong PC!");
                return null;
            }

            return newDetails;
        } catch (XmlPullParserException e) {
            e.printStackTrace();
            return null;
        } catch (IOException e) {
            return null;
        }
    }

    private static class ParallelPollTuple {
        public ComputerDetails.AddressTuple address;
        public ComputerDetails existingDetails;

        public boolean complete;
        public Thread pollingThread;
        public ComputerDetails returnedDetails;

        public ParallelPollTuple(ComputerDetails.AddressTuple address, ComputerDetails existingDetails) {
            this.address = address;
            this.existingDetails = existingDetails;
        }

        public void interrupt() {
            if (pollingThread != null) {
                pollingThread.interrupt();
            }
        }
    }

    private void startParallelPollThread(ParallelPollTuple tuple, HashSet<ComputerDetails.AddressTuple> uniqueAddresses) {
        // Don't bother starting a polling thread for an address that doesn't exist
        // or if the address has already been polled with an earlier tuple
        if (tuple.address == null || !uniqueAddresses.add(tuple.address)) {
            tuple.complete = true;
            tuple.returnedDetails = null;
            return;
        }

        tuple.pollingThread = new Thread() {
            @Override
            public void run() {
                ComputerDetails details = tryPollIp(tuple.existingDetails, tuple.address);

                synchronized (tuple) {
                    tuple.complete = true; // Done
                    tuple.returnedDetails = details; // Polling result

                    tuple.notify();
                }
            }
        };
        tuple.pollingThread.setName("Parallel Poll - "+tuple.address+" - "+tuple.existingDetails.name);
        tuple.pollingThread.start();
    }

    PollResult parallelPollPc(ComputerDetails details) throws InterruptedException {
        ApolloRouteStore.Profile v2Profile = ApolloRouteStore.findForComputer(details);
        if (v2Profile != null) {
            ComputerDetails cached = AuDeskBridgeManager.getCachedRemoteOnline(
                    v2Profile.apolloCertSha256, details.uuid, details.serverCert != null);
            return cached != null ? new PollResult(cached) : pollAuDeskV2(details, v2Profile);
        }
        ParallelPollTuple localInfo = new ParallelPollTuple(details.localAddress, details);
        ParallelPollTuple manualInfo = new ParallelPollTuple(details.manualAddress, details);
        ParallelPollTuple remoteInfo = new ParallelPollTuple(details.remoteAddress, details);
        ParallelPollTuple ipv6Info = new ParallelPollTuple(details.ipv6Address, details);

        // These must be started in order of precedence for the deduplication algorithm
        // to result in the correct behavior.
        HashSet<ComputerDetails.AddressTuple> uniqueAddresses = new HashSet<>();
        startParallelPollThread(localInfo, uniqueAddresses);
        startParallelPollThread(manualInfo, uniqueAddresses);
        startParallelPollThread(remoteInfo, uniqueAddresses);
        startParallelPollThread(ipv6Info, uniqueAddresses);

        try {
            // Check local first
            synchronized (localInfo) {
                while (!localInfo.complete) {
                    localInfo.wait();
                }

                if (localInfo.returnedDetails != null) {
                    localInfo.returnedDetails.activeAddress = localInfo.address;
                    return new PollResult(localInfo.returnedDetails);
                }
            }

            // Now manual
            synchronized (manualInfo) {
                while (!manualInfo.complete) {
                    manualInfo.wait();
                }

                if (manualInfo.returnedDetails != null) {
                    manualInfo.returnedDetails.activeAddress = manualInfo.address;
                    return new PollResult(manualInfo.returnedDetails);
                }
            }

            // Now remote IPv4
            synchronized (remoteInfo) {
                while (!remoteInfo.complete) {
                    remoteInfo.wait();
                }

                if (remoteInfo.returnedDetails != null) {
                    remoteInfo.returnedDetails.activeAddress = remoteInfo.address;
                    return new PollResult(remoteInfo.returnedDetails);
                }
            }

            // Now global IPv6
            synchronized (ipv6Info) {
                while (!ipv6Info.complete) {
                    ipv6Info.wait();
                }

                if (ipv6Info.returnedDetails != null) {
                    ipv6Info.returnedDetails.activeAddress = ipv6Info.address;
                    return new PollResult(ipv6Info.returnedDetails);
                }
            }
        } finally {
            // Stop any further polling if we've found a working address or we've been
            // interrupted by an attempt to stop polling.
            localInfo.interrupt();
            manualInfo.interrupt();
            remoteInfo.interrupt();
            ipv6Info.interrupt();
        }

        if (ApolloRouteSelector.appliesTo(details.serverCert)) {
            for (boolean ipv6 : new boolean[]{true, false}) {
                if (Thread.currentThread().isInterrupted()) throw new InterruptedException();

                ComputerDetails.AddressTuple relay = ApolloRouteSelector.relayAddress(ipv6);
                if (relay == null || !uniqueAddresses.add(relay)) continue;

                ComputerDetails result = tryPollIp(details, relay);
                if (result != null && result.pairState == PairingManager.PairState.PAIRED) {
                    result.activeAddress = relay;
                    // The relay's reported LocalIP must not replace the saved LAN address.
                    result.localAddress = null;
                    result.remoteAddress = null;
                    result.externalPort = details.externalPort;
                    return new PollResult(result);
                }
            }
        }

        return null;
    }

    PollResult pollAuDeskV2(ComputerDetails details, ApolloRouteStore.Profile profile)
            throws InterruptedException {
        LimelightCryptoProvider crypto = PlatformBinding.getCryptoProvider(this);
        ComputerDetails.AddressTuple lanAddr = ApolloRouteSelector.discoverVerifiedLanAddressV2(profile, crypto, null);
        if (lanAddr != null) {
            ComputerDetails result = tryPollIp(details, lanAddr);
            if (result != null) {
                result.activeAddress = lanAddr;
                result.externalPort = details.externalPort;
                return new PollResult(result);
            }
        }

        if (Thread.currentThread().isInterrupted()) throw new InterruptedException();
        if (AuDeskBridgeManager.hasActiveSlot()) return POLL_DEFERRED_BUSY;
        try (AuDeskBridgeManager.Lease lease = AuDeskBridgeManager.acquireRemote(
                profile, crypto, AuDeskBridgeManager.Priority.BACKGROUND, false, null)) {
            if (lease == null) return AuDeskBridgeManager.hasActiveSlot() ? POLL_DEFERRED_BUSY : null;
            ComputerDetails result = tryPollIp(details, lease.address);
            if (result == null) return null;

            result.viaAuDeskBridge = true;
            result.activeAddress = null;
            result.localAddress = null;
            result.remoteAddress = null;
            result.httpsPort = lease.httpsPort;
            result.externalPort = details.externalPort;
            return new PollResult(result, profile.apolloCertSha256);
        }
    }

    long resetNetworkState(ComputerDetails.State state) {
        synchronized (pollStateLock) {
            long generation = networkGeneration.incrementAndGet();
            AuDeskBridgeManager.invalidateAllOnlineCache();
            for (PollingTuple tuple : snapshotTuples()) {
                tuple.lastSuccessfulPollMs = 0;
                tuple.computer.state = state;
                tuple.computer.httpsServerInfoSynced = false;
                publishSnapshot(tuple.computer);
            }
            return generation;
        }
    }

    @Override
    public void onCreate() {
        // Bind to the discovery service
        bindService(new Intent(this, DiscoveryService.class),
                discoveryServiceConnection, Service.BIND_AUTO_CREATE);

        // Lookup or generate this device's UID
        idManager = new IdentityManager(this);

        // Initialize the DB
        dbManager = new ComputerDatabaseManager(this);
        dbRefCount.set(1);

        // Grab known machines into our computer list
        if (!getLocalDatabaseReference()) {
            return;
        }

        for (ComputerDetails computer : dbManager.getAllComputers()) {
            // Add tuples for each computer
            saveAndPublishTuple(computer.uuid, networkGeneration.get(), false, () -> computer);
        }

        releaseLocalDatabaseReference();

        // Monitor for network changes to invalidate our PC state
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N) {
            networkCallback = new ConnectivityManager.NetworkCallback() {
                @Override
                public void onAvailable(Network network) {
                    LimeLog.info("Resetting PC state for new available network");
                    resetNetworkState(ComputerDetails.State.UNKNOWN);
                }

                @Override
                public void onLost(Network network) {
                    LimeLog.info("Offlining PCs due to network loss");
                    resetNetworkState(ComputerDetails.State.OFFLINE);
                }
            };

            ConnectivityManager connMgr = (ConnectivityManager) getSystemService(Context.CONNECTIVITY_SERVICE);
            connMgr.registerDefaultNetworkCallback(networkCallback);
        }
    }

    @Override
    public void onDestroy() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N) {
            ConnectivityManager connMgr = (ConnectivityManager) getSystemService(Context.CONNECTIVITY_SERVICE);
            connMgr.unregisterNetworkCallback(networkCallback);
        }

        if (discoveryBinder != null) {
            // Unbind from the discovery service
            unbindService(discoveryServiceConnection);
        }

        // FIXME: Should await termination here but we have timeout issues in HttpURLConnection

        // Remove the initial DB reference
        releaseLocalDatabaseReference();
    }

    @Override
    public IBinder onBind(Intent intent) {
        return binder;
    }

    private static ComputerDetails readAuthenticatedServerInfo(NvHTTP http, String uuid) {
        try {
            ComputerDetails details = http.getComputerDetails(true);
            if (details.httpsServerInfoSynced && uuid.equals(details.uuid)) return details;
        } catch (IOException | XmlPullParserException ignored) {
            // App-list polling can retry capability discovery after a temporary error.
        }
        return null;
    }

    private static void applyServerInfo(ComputerDetails current, ComputerDetails refreshed,
                                        ComputerDetails.AddressTuple address, int httpsPort, boolean bridged) {
        refreshed.rawAppList = current.rawAppList;
        refreshed.boxArtRevision = current.boxArtRevision;
        refreshed.viaAuDeskBridge = bridged;
        if (bridged) {
            refreshed.localAddress = null;
            refreshed.remoteAddress = null;
            refreshed.externalPort = current.externalPort;
        } else {
            refreshed.activeAddress = address;
        }
        if (httpsPort != 0) refreshed.httpsPort = httpsPort;
        current.update(refreshed);
    }

    static class AppListResult {
        final String raw;
        final List<NvApp> apps;
        final boolean cachedBoxArt;

        AppListResult(String raw, List<NvApp> apps, boolean cachedBoxArt) {
            this.raw = raw;
            this.apps = apps;
            this.cachedBoxArt = cachedBoxArt;
        }
    }

    public class ApplistPoller {
        private Thread thread;
        private final ComputerDetails computer;
        private final Object pollEvent = new Object();
        private boolean receivedAppList = false;

        public ApplistPoller(ComputerDetails computer) {
            this.computer = computer;
        }

        public void pollNow() {
            synchronized (pollEvent) {
                pollEvent.notify();
            }
        }

        private boolean waitPollingDelay() {
            try {
                synchronized (pollEvent) {
                    if (receivedAppList) {
                        // If we've already reported an app list successfully,
                        // wait the full polling period
                        pollEvent.wait(APPLIST_POLLING_PERIOD_MS);
                    }
                    else {
                        // If we've failed to get an app list so far, retry much earlier
                        pollEvent.wait(APPLIST_FAILED_POLLING_RETRY_MS);
                    }
                }
            } catch (InterruptedException e) {
                return false;
            }

            return thread != null && !thread.isInterrupted();
        }

        public void start() {
            thread = new Thread() {
                @Override
                public void run() {
                    int emptyAppListResponses = 0;
                    do {
                        long generation;
                        PollingTuple tuple;
                        ComputerDetails seed;
                        synchronized (pollStateLock) {
                            generation = networkGeneration.get();
                            tuple = computer.uuid == null ? null : findTuple(computer.uuid);
                            if (tuple == null) break;
                            seed = new ComputerDetails(tuple.computer);
                            if (seed.state != ComputerDetails.State.ONLINE ||
                                    seed.pairState != PairingManager.PairState.PAIRED) {
                                publishSnapshot(seed);
                                continue;
                            }
                        }

                        if (seed.uuid == null) continue;

                        try {
                            AppListResult result = fetchAppListRaw(seed, tuple, generation);
                            if (networkGeneration.get() != generation) continue;

                            String appList = result.raw;
                            List<NvApp> list = result.apps;
                            if (list.isEmpty()) {
                                LimeLog.warning("Empty app list received from "+computer.uuid);

                                // The app list might actually be empty, so if we get an empty response a few times
                                // in a row, we'll go ahead and believe it.
                                emptyAppListResponses++;
                            }
                            if (!appList.isEmpty() &&
                                    (!list.isEmpty() || emptyAppListResponses >= EMPTY_LIST_THRESHOLD)) {
                                // Open the cache file
                                try (final OutputStream cacheOut = CacheHelper.openCacheFileForOutput(
                                        getCacheDir(), "applist", computer.uuid)
                                ) {
                                    CacheHelper.writeStringToOutputStream(cacheOut, appList);
                                } catch (IOException e) {
                                    e.printStackTrace();
                                }

                                // Reset empty count if it wasn't empty this time
                                if (!list.isEmpty()) {
                                    emptyAppListResponses = 0;
                                }

                                synchronized (pollStateLock) {
                                    if (!isCurrent(tuple, generation) || thread == null) continue;
                                    ComputerDetails current = tuple.computer;
                                    current.rawAppList = appList;
                                    if (result.cachedBoxArt) current.boxArtRevision++;
                                    receivedAppList = true;
                                    publishSnapshot(current);
                                }
                            }
                            else if (appList.isEmpty()) {
                                LimeLog.warning("Null app list received from "+computer.uuid);
                            }
                        } catch (IOException e) {
                            e.printStackTrace();
                        } catch (XmlPullParserException e) {
                            e.printStackTrace();
                        }
                    } while (waitPollingDelay());
                }
            };
            thread.setName("App list polling thread for " + computer.name);
            thread.start();
        }

        private boolean isCurrent(PollingTuple tuple, long generation) {
            return networkGeneration.get() == generation && !Thread.currentThread().isInterrupted() &&
                    findTuple(tuple.computer.uuid) == tuple;
        }

        AppListResult fetchAppListRaw(ComputerDetails seed, PollingTuple tuple, long generation)
                throws IOException, XmlPullParserException {
            com.limelight.nvstream.http.LimelightCryptoProvider crypto =
                    PlatformBinding.getCryptoProvider(ComputerManagerService.this);
            ApolloRouteStore.Profile profile = ApolloRouteStore.findForComputer(seed);
            ComputerDetails.AddressTuple direct = seed.activeAddress;
            boolean hasDirectAddress = direct != null && !seed.viaAuDeskBridge &&
                    !AuDeskBridgeManager.isLoopbackAddress(direct);

            if (hasDirectAddress) {
                try {
                    synchronized (tuple.networkLock) {
                        return pollAppList(tuple, generation, null, direct, seed.httpsPort, null);
                    }
                } catch (IOException directErr) {
                    if (profile == null) throw directErr;
                }
            }

            if (profile == null) throw new IOException("No active address for app list");
            try (AuDeskBridgeManager.Lease lease = AuDeskBridgeManager.acquire(
                    profile, crypto, AuDeskBridgeManager.Priority.INTERACTIVE, false, null,
                    hasDirectAddress ? direct : null)) {
                if (lease == null) throw new IOException("Unable to acquire AuDesk tunnel for app list");
                synchronized (tuple.networkLock) {
                    return pollAppList(tuple, generation, profile, lease.address, lease.httpsPort, lease);
                }
            }
        }

        private AppListResult pollAppList(PollingTuple tuple, long generation, ApolloRouteStore.Profile profile,
                                          ComputerDetails.AddressTuple address, int httpsPort, AuDeskBridgeManager.Lease lease)
                throws IOException, XmlPullParserException {
            ComputerDetails current = tuple.computer;
            X509Certificate cert;
            boolean needsServerInfo;
            synchronized (pollStateLock) {
                if (!isCurrent(tuple, generation) || (lease != null && !lease.isValid())) {
                    throw new IOException("App-list route expired");
                }
                cert = current.serverCert;
                needsServerInfo = cert != null && !current.httpsServerInfoSynced;
            }

            boolean bridged = lease != null && lease.isBridged();
            NvHTTP http = new NvHTTP(address, httpsPort, idManager.getUniqueId(), cert,
                    PlatformBinding.getCryptoProvider(ComputerManagerService.this));
            String raw = http.getAppListRaw();
            if (needsServerInfo && (lease == null || lease.isValid()) && !Thread.currentThread().isInterrupted()) {
                ComputerDetails refreshed = readAuthenticatedServerInfo(http, current.uuid);
                synchronized (pollStateLock) {
                    if (refreshed != null && isCurrent(tuple, generation) &&
                            (lease == null || lease.isValid())) {
                        applyServerInfo(current, refreshed, address, httpsPort, bridged);
                        ApolloRouteStore.refreshSandboxHostName(ApolloRouteStore.findByCert(current.serverCert), current);
                        publishSnapshot(current);
                    }
                }
            }

            List<NvApp> apps = NvHTTP.getAppListByReader(new StringReader(raw));
            boolean cachedArt = bridged && isCurrent(tuple, generation) &&
                    NetworkAssetLoader.prefetchBoxArt(new DiskAssetLoader(ComputerManagerService.this),
                            current, apps, http, lease);
            if (bridged) {
                synchronized (pollStateLock) {
                    if (isCurrent(tuple, generation) && lease.isValid() && current.httpsServerInfoSynced) {
                        AuDeskBridgeManager.recordRemoteOnline(profile.apolloCertSha256, current);
                    }
                }
            }
            return new AppListResult(raw, apps, cachedArt);
        }

        public void stop() {
            if (thread != null) {
                thread.interrupt();

                // Don't join here because we might be blocked on network I/O

                thread = null;
            }
        }
    }
}

class PollingTuple {
    public volatile Thread thread;
    public final ComputerDetails computer;
    public final Object networkLock;
    public long lastSuccessfulPollMs;

    public PollingTuple(ComputerDetails computer, Thread thread) {
        this.computer = computer;
        this.thread = thread;
        this.networkLock = new Object();
    }
}

class ReachabilityTuple {
    public final String reachableAddress;
    public final ComputerDetails computer;

    public ReachabilityTuple(ComputerDetails computer, String reachableAddress) {
        this.computer = computer;
        this.reachableAddress = reachableAddress;
    }
}
