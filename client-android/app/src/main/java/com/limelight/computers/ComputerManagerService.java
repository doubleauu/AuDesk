package com.limelight.computers;

import java.io.IOException;
import java.io.OutputStream;
import java.io.StringReader;
import java.net.Inet4Address;
import java.net.InetAddress;
import java.net.UnknownHostException;
import java.util.HashSet;
import java.util.LinkedList;
import java.util.List;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.locks.Lock;
import java.util.concurrent.locks.ReentrantLock;

import com.limelight.LimeLog;
import com.limelight.binding.PlatformBinding;
import com.limelight.discovery.DiscoveryService;
import com.limelight.nvstream.NvConnection;
import com.limelight.nvstream.http.ComputerDetails;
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
    private static final ComputerDetails POLL_DEFERRED_BUSY = new ComputerDetails();

    private enum PollOutcome {
        ONLINE, OFFLINE, BUSY_DEFERRED
    }

    private final ComputerManagerBinder binder = new ComputerManagerBinder();

    private ComputerDatabaseManager dbManager;
    private final AtomicInteger dbRefCount = new AtomicInteger(0);

    private IdentityManager idManager;
    private final LinkedList<PollingTuple> pollingTuples = new LinkedList<>();
    private ComputerManagerListener listener = null;
    private final AtomicInteger activePolls = new AtomicInteger(0);
    private boolean pollingActive = false;
    private final Lock defaultNetworkLock = new ReentrantLock();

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

    // Returns true if the details object was modified
    private boolean runPoll(ComputerDetails details, boolean newPc, int offlineCount) throws InterruptedException {
        if (!getLocalDatabaseReference()) {
            return false;
        }

        final int pollTriesBeforeOffline = details.state == ComputerDetails.State.UNKNOWN ?
                INITIAL_POLL_TRIES : OFFLINE_POLL_TRIES;

        activePolls.incrementAndGet();

        // Poll the machine
        try {
            PollOutcome outcome = pollComputerOutcome(details);
            if (outcome == PollOutcome.BUSY_DEFERRED) {
                // Loopback bridge is actively held by a foreground interactive/stream operation (#02, #14):
                // never count this as an offline attempt or close AppView!
                releaseLocalDatabaseReference();
                return true;
            }
            if (outcome != PollOutcome.ONLINE) {
                if (!newPc && offlineCount < pollTriesBeforeOffline) {
                    // Return without calling the listener
                    releaseLocalDatabaseReference();
                    return false;
                }

                details.state = ComputerDetails.State.OFFLINE;
            }
        } catch (InterruptedException e) {
            releaseLocalDatabaseReference();
            throw e;
        } finally {
            activePolls.decrementAndGet();
        }

        // If it's online, update our persistent state
        if (details.state == ComputerDetails.State.ONLINE) {
            ComputerDetails existingComputer = dbManager.getComputerByUUID(details.uuid);

            // Check if it's in the database because it could have been
            // removed after this was issued
            if (!newPc && existingComputer == null) {
                // It's gone
                releaseLocalDatabaseReference();
                return false;
            }

            // If we already have an entry for this computer in the DB, we must
            // combine the existing data with this new data (which may be partially available
            // due to detecting the PC via mDNS) without the saved external address. If we
            // write to the DB without doing this first, we can overwrite our existing data.
            if (existingComputer != null) {
                existingComputer.update(details);
                dbManager.updateComputer(existingComputer);
            }
            else {
                try {
                    // If the active address is a site-local address (RFC 1918),
                    // then use STUN to populate the external address field if
                    // it's not set already.
                    if (details.remoteAddress == null && details.activeAddress != null &&
                            !AuDeskBridgeManager.isLoopbackAddress(details.activeAddress)) {
                        InetAddress addr = InetAddress.getByName(details.activeAddress.address);
                        if (addr.isSiteLocalAddress()) {
                            populateExternalAddress(details);
                        }
                    }
                } catch (UnknownHostException ignored) {}

                dbManager.updateComputer(details);
            }
        }

        // Don't call the listener if this is a failed lookup of a new PC
        if ((!newPc || details.state == ComputerDetails.State.ONLINE) && listener != null) {
            listener.notifyComputerUpdated(details);
        }

        releaseLocalDatabaseReference();
        return true;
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
                            // Check if this poll has modified the details
                            if (!runPoll(tuple.computer, false, offlineCount)) {
                                LimeLog.warning(tuple.computer.name + " is offline (try " + offlineCount + ")");
                                offlineCount++;
                            } else {
                                tuple.lastSuccessfulPollMs = SystemClock.elapsedRealtime();
                                offlineCount = 0;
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

            synchronized (pollingTuples) {
                for (PollingTuple tuple : pollingTuples) {
                    // Enforce the poll data TTL
                    if (SystemClock.elapsedRealtime() - tuple.lastSuccessfulPollMs > POLL_DATA_TTL_MS) {
                        LimeLog.info("Timing out polled state for "+tuple.computer.name);
                        tuple.computer.state = ComputerDetails.State.UNKNOWN;
                    }

                    // Report this computer initially
                    listener.notifyComputerUpdated(tuple.computer);

                    // This polling thread might already be there
                    if (tuple.thread == null) {
                        tuple.thread = createPollingThread(tuple);
                        tuple.thread.start();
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

        /** Persists newly pinned serverCert & PAIRED state to SQLite immediately after pairing (#01). */
        public boolean commitPairedComputer(String uuid, java.security.cert.X509Certificate serverCert, boolean viaAuDeskBridge) {
            return ComputerManagerService.this.commitPairedComputer(uuid, serverCert, viaAuDeskBridge);
        }

        public void removeComputer(ComputerDetails computer) {
            ComputerManagerService.this.removeComputer(computer);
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
            // Never acquire tuple.networkLock while holding pollingTuples (prevents lock-order inversion deadlock!).
            PollingTuple target = null;
            synchronized (pollingTuples) {
                for (PollingTuple tuple : pollingTuples) {
                    if (uuid.equals(tuple.computer.uuid)) {
                        target = tuple;
                        break;
                    }
                }
            }
            if (target != null) {
                synchronized (target.networkLock) {
                    target.computer.state = ComputerDetails.State.UNKNOWN;
                    ApolloRouteStore.Profile p = ApolloRouteStore.findForComputer(target.computer);
                    if (p != null) {
                        AuDeskBridgeManager.invalidateOnlineCache(p.apolloCertSha256);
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

    void addTuple(ComputerDetails details) {
        synchronized (pollingTuples) {
            for (PollingTuple tuple : pollingTuples) {
                // Check if this is the same computer
                if (tuple.computer.uuid.equals(details.uuid)) {
                    // Update the saved computer with potentially new details
                    tuple.computer.update(details);

                    // Start a polling thread if polling is active
                    if (pollingActive && tuple.thread == null) {
                        tuple.thread = createPollingThread(tuple);
                        tuple.thread.start();
                    }

                    // Found an entry so we're done
                    return;
                }
            }

            // If we got here, we didn't find an entry
            PollingTuple tuple = new PollingTuple(details, null);
            if (pollingActive) {
                tuple.thread = createPollingThread(tuple);
            }
            pollingTuples.add(tuple);
            if (tuple.thread != null) {
                tuple.thread.start();
            }
        }
    }

    public boolean addComputerBlocking(ComputerDetails fakeDetails) throws InterruptedException {
        // Block while we try to fill the details

        // We cannot use runPoll() here because it will attempt to persist the state of the machine
        // in the database, which would be bad because we don't have our pinned cert loaded yet.
        if (pollComputer(fakeDetails)) {
            // See if we have record of this PC to pull its pinned cert
            synchronized (pollingTuples) {
                for (PollingTuple tuple : pollingTuples) {
                    if (tuple.computer.uuid.equals(fakeDetails.uuid)) {
                        fakeDetails.serverCert = tuple.computer.serverCert;
                        break;
                    }
                }
            }

            // Poll again, possibly with the pinned cert, to get accurate pairing information.
            // This will insert the host into the database too.
            runPoll(fakeDetails, true, 0);
        }

        // If the machine is reachable, it was successful
        if (fakeDetails.state == ComputerDetails.State.ONLINE) {
            LimeLog.info("New PC ("+fakeDetails.name+") is UUID "+fakeDetails.uuid);

            // Start a polling thread for this machine
            addTuple(fakeDetails);
            return true;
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
        ComputerDetails seed = new ComputerDetails();
        ComputerDetails polled = tryPollIp(seed, probeAddr);
        if (polled == null || polled.uuid == null) {
            return null;
        }

        // Preserve any already-pinned cert for this UUID and re-poll for accurate pairState.
        synchronized (pollingTuples) {
            for (PollingTuple tuple : pollingTuples) {
                if (tuple.computer.uuid != null && tuple.computer.uuid.equals(polled.uuid)) {
                    seed.uuid = tuple.computer.uuid;
                    seed.serverCert = tuple.computer.serverCert;
                    break;
                }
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

        if (!getLocalDatabaseReference()) {
            return null;
        }
        boolean dbSaved;
        try {
            ComputerDetails existing = dbManager.getComputerByUUID(polled.uuid);
            if (existing != null) {
                existing.update(polled);
                dbSaved = dbManager.updateComputer(existing);
                polled = existing;
            } else {
                dbSaved = dbManager.updateComputer(polled);
            }
        } finally {
            releaseLocalDatabaseReference();
        }
        if (!dbSaved) {
            LimeLog.warning("Failed to persist AuDesk computer to SQLite DB: " + polled.uuid);
            return null;
        }

        if (certSha256 != null) {
            ApolloRouteStore.markPcAdded(this, certSha256, polled.uuid);
            if (polled.viaAuDeskBridge) {
                AuDeskBridgeManager.recordRemoteOnline(certSha256, polled);
            }
        }
        addTuple(polled);
        if (listener != null) {
            listener.notifyComputerUpdated(polled);
        }
        return polled;
    }

    public boolean commitPairedComputer(String uuid, java.security.cert.X509Certificate serverCert, boolean viaAuDeskBridge) {
        if (uuid == null || serverCert == null) return false;
        // Release pollingTuples BEFORE acquiring tuple.networkLock to eliminate lock-order inversion!
        PollingTuple matched = null;
        synchronized (pollingTuples) {
            for (PollingTuple tuple : pollingTuples) {
                if (uuid.equals(tuple.computer.uuid)) {
                    matched = tuple;
                    break;
                }
            }
        }
        if (matched == null) return false;

        ComputerDetails candidate;
        synchronized (matched.networkLock) {
            candidate = new ComputerDetails(matched.computer);
            candidate.serverCert = serverCert;
            candidate.pairState = PairingManager.PairState.PAIRED;
            candidate.state = ComputerDetails.State.ONLINE;
            if (viaAuDeskBridge) {
                candidate.viaAuDeskBridge = true;
                candidate.activeAddress = null;
            }
        }

        if (!getLocalDatabaseReference()) {
            return false;
        }
        boolean dbSaved;
        try {
            ComputerDetails existing = dbManager.getComputerByUUID(uuid);
            if (existing != null) {
                existing.update(candidate);
                dbSaved = dbManager.updateComputer(existing);
            } else {
                dbSaved = dbManager.updateComputer(candidate);
            }
        } finally {
            releaseLocalDatabaseReference();
        }
        if (!dbSaved) {
            LimeLog.warning("Failed to persist paired serverCert to SQLite DB: " + uuid);
            return false;
        }

        synchronized (matched.networkLock) {
            matched.computer.serverCert = serverCert;
            matched.computer.pairState = PairingManager.PairState.PAIRED;
            matched.computer.state = ComputerDetails.State.ONLINE;
            if (viaAuDeskBridge) {
                matched.computer.viaAuDeskBridge = true;
                matched.computer.activeAddress = null;
            }
        }
        return true;
    }

    public void removeComputer(ComputerDetails computer) {
        if (!getLocalDatabaseReference()) {
            return;
        }

        // Remove it from the database
        dbManager.deleteComputer(computer);

        synchronized (pollingTuples) {
            // Remove the computer from the computer list
            for (PollingTuple tuple : pollingTuples) {
                if (tuple.computer.uuid.equals(computer.uuid)) {
                    if (tuple.thread != null) {
                        // Interrupt the thread on this entry
                        tuple.thread.interrupt();
                        tuple.thread = null;
                    }
                    pollingTuples.remove(tuple);
                    break;
                }
            }
        }

        releaseLocalDatabaseReference();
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

    ComputerDetails parallelPollPc(ComputerDetails details) throws InterruptedException {
        ApolloRouteStore.Profile v2Profile = ApolloRouteStore.findForComputer(details);
        if (v2Profile != null) {
            ComputerDetails cached = AuDeskBridgeManager.getCachedRemoteOnline(v2Profile.apolloCertSha256, details.uuid);
            if (cached != null) return cached;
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
                    return localInfo.returnedDetails;
                }
            }

            // Now manual
            synchronized (manualInfo) {
                while (!manualInfo.complete) {
                    manualInfo.wait();
                }

                if (manualInfo.returnedDetails != null) {
                    manualInfo.returnedDetails.activeAddress = manualInfo.address;
                    return manualInfo.returnedDetails;
                }
            }

            // Now remote IPv4
            synchronized (remoteInfo) {
                while (!remoteInfo.complete) {
                    remoteInfo.wait();
                }

                if (remoteInfo.returnedDetails != null) {
                    remoteInfo.returnedDetails.activeAddress = remoteInfo.address;
                    return remoteInfo.returnedDetails;
                }
            }

            // Now global IPv6
            synchronized (ipv6Info) {
                while (!ipv6Info.complete) {
                    ipv6Info.wait();
                }

                if (ipv6Info.returnedDetails != null) {
                    ipv6Info.returnedDetails.activeAddress = ipv6Info.address;
                    return ipv6Info.returnedDetails;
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

        if (v2Profile != null) {
            com.limelight.nvstream.http.LimelightCryptoProvider crypto =
                    PlatformBinding.getCryptoProvider(ComputerManagerService.this);
            // 1. Try dynamic campus/LAN candidate first (zero tunnel overhead).
            ComputerDetails.AddressTuple lanAddr = ApolloRouteSelector.discoverVerifiedLanAddressV2(
                    v2Profile, crypto, null);
            if (lanAddr != null && uniqueAddresses.add(lanAddr)) {
                ComputerDetails result = tryPollIp(details, lanAddr);
                if (result != null) {
                    result.viaAuDeskBridge = false;
                    result.activeAddress = lanAddr;
                    result.externalPort = details.externalPort;
                    return result;
                }
            }
            // The LAN probe above already ran, including its HTTP identity check.
            if (Thread.currentThread().isInterrupted()) throw new InterruptedException();
            if (AuDeskBridgeManager.hasActiveSlot()) {
                return POLL_DEFERRED_BUSY;
            }
            try (AuDeskBridgeManager.Lease lease = AuDeskBridgeManager.acquireRemote(
                    v2Profile, crypto, AuDeskBridgeManager.Priority.BACKGROUND, false, null)) {
                if (lease == null && AuDeskBridgeManager.hasActiveSlot()) {
                    return POLL_DEFERRED_BUSY;
                }
                if (lease != null) {
                    ComputerDetails result = tryPollIp(details, lease.address);
                    if (result != null) {
                        result.viaAuDeskBridge = true;
                        result.activeAddress = null;
                        result.localAddress = null;
                        result.remoteAddress = null;
                        result.httpsPort = lease.httpsPort;
                        result.externalPort = details.externalPort;
                        AuDeskBridgeManager.recordRemoteOnline(v2Profile.apolloCertSha256, result);
                        return result;
                    }
                }
            }
        } else if (ApolloRouteSelector.appliesTo(details.serverCert)) {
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
                    return result;
                }
            }
        }

        return null;
    }

    private PollOutcome pollComputerOutcome(ComputerDetails details) throws InterruptedException {
        // Poll all addresses in parallel to speed up the process
        LimeLog.info("Starting parallel poll for "+details.name+" ("+details.localAddress +", "+details.remoteAddress +", "+details.manualAddress+", "+details.ipv6Address+")");
        ComputerDetails polledDetails = parallelPollPc(details);
        if (polledDetails == POLL_DEFERRED_BUSY) {
            LimeLog.info("Parallel poll for "+details.name+" deferred (AuDesk bridge active)");
            return PollOutcome.BUSY_DEFERRED;
        }
        LimeLog.info("Parallel poll for "+details.name+" returned address: "+ (polledDetails != null && polledDetails.viaAuDeskBridge ? "<audesk-tunnel>" : details.activeAddress));

        if (polledDetails != null) {
            details.update(polledDetails);
            return PollOutcome.ONLINE;
        }
        else {
            return PollOutcome.OFFLINE;
        }
    }

    private boolean pollComputer(ComputerDetails details) throws InterruptedException {
        return pollComputerOutcome(details) == PollOutcome.ONLINE;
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
            addTuple(computer);
        }

        releaseLocalDatabaseReference();

        // Monitor for network changes to invalidate our PC state
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N) {
            networkCallback = new ConnectivityManager.NetworkCallback() {
                @Override
                public void onAvailable(Network network) {
                    LimeLog.info("Resetting PC state for new available network");
                    AuDeskBridgeManager.invalidateAllOnlineCache();
                    synchronized (pollingTuples) {
                        for (PollingTuple tuple : pollingTuples) {
                            tuple.computer.state = ComputerDetails.State.UNKNOWN;
                            if (listener != null) {
                                listener.notifyComputerUpdated(tuple.computer);
                            }
                        }
                    }
                }

                @Override
                public void onLost(Network network) {
                    LimeLog.info("Offlining PCs due to network loss");
                    AuDeskBridgeManager.invalidateAllOnlineCache();
                    synchronized (pollingTuples) {
                        for (PollingTuple tuple : pollingTuples) {
                            tuple.computer.state = ComputerDetails.State.OFFLINE;
                            if (listener != null) {
                                listener.notifyComputerUpdated(tuple.computer);
                            }
                        }
                    }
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

        private PollingTuple getPollingTuple(ComputerDetails details) {
            synchronized (pollingTuples) {
                for (PollingTuple tuple : pollingTuples) {
                    if (details.uuid.equals(tuple.computer.uuid)) {
                        return tuple;
                    }
                }
            }

            return null;
        }

        public void start() {
            thread = new Thread() {
                @Override
                public void run() {
                    int emptyAppListResponses = 0;
                    do {
                        // Can't poll if it's not online or paired
                        if (computer.state != ComputerDetails.State.ONLINE ||
                                computer.pairState != PairingManager.PairState.PAIRED) {
                            if (listener != null) {
                                listener.notifyComputerUpdated(computer);
                            }
                            continue;
                        }

                        // Can't poll if there's no UUID yet
                        if (computer.uuid == null) {
                            continue;
                        }

                        PollingTuple tuple = getPollingTuple(computer);

                        try {
                            String appList = fetchAppListRaw(computer, tuple);

                            List<NvApp> list = NvHTTP.getAppListByReader(new StringReader(appList));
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

                                // Update the computer
                                computer.rawAppList = appList;
                                receivedAppList = true;

                                // Notify that the app list has been updated
                                // and ensure that the thread is still active
                                if (listener != null && thread != null) {
                                    listener.notifyComputerUpdated(computer);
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

        private String fetchAppListRaw(ComputerDetails computer, PollingTuple tuple) throws IOException, XmlPullParserException {
            com.limelight.nvstream.http.LimelightCryptoProvider crypto =
                    PlatformBinding.getCryptoProvider(ComputerManagerService.this);
            ApolloRouteStore.Profile auDeskProfile = ApolloRouteStore.findForComputer(computer);

            // 1. Try direct address if present and not marked bridged/loopback.
            if (computer.activeAddress != null && !computer.viaAuDeskBridge &&
                    !AuDeskBridgeManager.isLoopbackAddress(computer.activeAddress)) {
                try {
                    NvHTTP directHttp = new NvHTTP(computer.activeAddress, computer.httpsPort,
                            idManager.getUniqueId(), computer.serverCert, crypto);
                    if (tuple != null) {
                        synchronized (tuple.networkLock) {
                            return directHttp.getAppListRaw();
                        }
                    }
                    return directHttp.getAppListRaw();
                } catch (IOException directErr) {
                    if (auDeskProfile == null) {
                        throw directErr;
                    }
                    LimeLog.info("Direct app list failed, falling back to AuDesk lease: " + directErr.getMessage());
                }
            }

            if (auDeskProfile == null) {
                throw new IOException("No active address for " + computer.name);
            }

            // 2. Acquire an INTERACTIVE AuDesk route lease and hold it open until the full XML response is read (#02).
            try (AuDeskBridgeManager.Lease lease = AuDeskBridgeManager.acquire(
                    auDeskProfile, crypto, AuDeskBridgeManager.Priority.INTERACTIVE, false, null)) {
                if (lease == null) {
                    throw new IOException("Unable to acquire AuDesk tunnel for app list");
                }
                NvHTTP tunnelHttp = new NvHTTP(lease.address, lease.httpsPort,
                        idManager.getUniqueId(), computer.serverCert, crypto);
                String raw;
                if (tuple != null) {
                    synchronized (tuple.networkLock) {
                        if (!lease.isValid()) {
                            throw new IOException("AuDesk lease preempted before app list request");
                        }
                        raw = tunnelHttp.getAppListRaw();
                    }
                } else {
                    if (!lease.isValid()) {
                        throw new IOException("AuDesk lease preempted before app list request");
                    }
                    raw = tunnelHttp.getAppListRaw();
                }
                if (lease.isBridged()) {
                    AuDeskBridgeManager.recordRemoteOnline(auDeskProfile.apolloCertSha256, computer);
                }
                return raw;
            }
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
    public Thread thread;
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
