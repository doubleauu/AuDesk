package com.limelight.grid.assets;

import android.content.Context;
import android.os.SystemClock;

import com.limelight.binding.PlatformBinding;
import com.limelight.nvstream.ApolloRouteStore;
import com.limelight.nvstream.ApolloRouteSelector;
import com.limelight.nvstream.http.ComputerDetails;
import com.limelight.nvstream.http.LimelightCryptoProvider;
import com.limelight.nvstream.http.NvApp;
import com.limelight.nvstream.http.NvHTTP;
import com.limelight.utils.CacheHelper;

import java.io.ByteArrayInputStream;
import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.util.List;

public class NetworkAssetLoader {
    private static final int MAX_BATCH_REQUESTS = 8;
    private static final long MAX_BATCH_TIME_MS = 3000;
    private static final long ASSET_TIMEOUT_MS = 1500;

    private final Context context;
    private final String uniqueId;
    private final DiskAssetLoader diskLoader;

    public NetworkAssetLoader(Context context, String uniqueId) {
        this.context = context;
        this.uniqueId = uniqueId;
        this.diskLoader = new DiskAssetLoader(context);
    }

    public InputStream getBitmapStream(CachedAppAssetLoader.LoaderTuple tuple) {
        ComputerDetails computer = tuple.computer;
        LimelightCryptoProvider crypto = PlatformBinding.getCryptoProvider(context);
        ComputerDetails.AddressTuple address = computer.activeAddress;
        if (address != null && computer.state == ComputerDetails.State.ONLINE) {
            try {
                NvHTTP http = new NvHTTP(address, computer.httpsPort, uniqueId, computer.serverCert,
                        crypto, computer.portOffset);
                return http.getBoxArt(tuple.app, ASSET_TIMEOUT_MS);
            } catch (IOException ignored) {
                // A bound host may have moved to a different route.
            }
        }

        try {
            if (diskLoader.checkCacheExists(tuple)) return diskLoader.openCachedStream(tuple);
            ApolloRouteStore.Profile profile = ApolloRouteStore.findForComputer(computer);
            if (profile == null) return null;
            NvHTTP http = ApolloRouteSelector.openControl(profile, crypto, computer.serverCert, uniqueId, computer.uuid);
            return http == null ? null : http.getBoxArt(tuple.app, ASSET_TIMEOUT_MS);
        } catch (IOException ignored) {
            return null;
        }
    }

    public static boolean prefetchBoxArt(DiskAssetLoader diskLoader, ComputerDetails computer,
                                         List<NvApp> apps, NvHTTP http) {
        long deadline = SystemClock.elapsedRealtime() + MAX_BATCH_TIME_MS;
        int requests = 0;
        boolean cached = false;
        for (NvApp app : apps) {
            long remaining = deadline - SystemClock.elapsedRealtime();
            if (Thread.currentThread().isInterrupted() || requests == MAX_BATCH_REQUESTS || remaining <= 0) break;
            CachedAppAssetLoader.LoaderTuple tuple = new CachedAppAssetLoader.LoaderTuple(computer, app);
            if (diskLoader.checkCacheExists(tuple)) continue;

            requests++;
            try {
                byte[] bytes = readBoxArt(http, app, Math.min(remaining, ASSET_TIMEOUT_MS));
                if (Thread.currentThread().isInterrupted()) break;
                cached |= diskLoader.populateCacheWithStream(tuple, new ByteArrayInputStream(bytes));
            } catch (IOException ignored) {
                // A missing or oversized cover should not prevent the app list from loading.
            }
        }
        return cached;
    }

    private static byte[] readBoxArt(NvHTTP http, NvApp app, long timeoutMs) throws IOException {
        ByteArrayOutputStream bytes = new ByteArrayOutputStream();
        try (InputStream input = http.getBoxArt(app, timeoutMs)) {
            CacheHelper.writeInputStreamToOutputStream(input, bytes, DiskAssetLoader.MAX_ASSET_SIZE + 1);
        }
        if (bytes.size() == 0) throw new IOException("Empty box art");
        return bytes.toByteArray();
    }
}
