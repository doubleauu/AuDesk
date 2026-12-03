package com.limelight.nvstream;

import android.content.Context;

import androidx.test.core.app.ApplicationProvider;

import com.limelight.grid.assets.CachedAppAssetLoader.LoaderTuple;
import com.limelight.grid.assets.DiskAssetLoader;
import com.limelight.grid.assets.NetworkAssetLoader;
import com.limelight.nvstream.http.ComputerDetails;
import com.limelight.nvstream.http.NvApp;
import com.limelight.nvstream.http.NvHTTP;

import org.junit.Test;
import org.junit.runner.RunWith;
import org.mockito.MockedConstruction;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;

import java.io.ByteArrayInputStream;
import java.io.IOException;
import java.io.InputStream;
import java.util.List;

import static org.junit.Assert.*;
import static org.mockito.Mockito.*;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33)
public class NativeRelayBoxArtTest {
    @Test
    public void coverUsesTheMappedHttpsPortForEachHost() throws Exception {
        Context context = ApplicationProvider.getApplicationContext();
        NetworkAssetLoader loader = new NetworkAssetLoader(context, "test-client");
        byte[] data = {1, 2, 3};
        for (int offset : List.of(0, 100)) {
            ComputerDetails pc = new ComputerDetails();
            pc.uuid = "cover-" + offset;
            pc.state = ComputerDetails.State.ONLINE;
            pc.viaAuDeskRelay = true;
            pc.activeAddress = new ComputerDetails.AddressTuple("192.0.2.10", 47989 + offset);
            pc.httpsPort = 47984 + offset;
            pc.portOffset = offset;
            try (MockedConstruction<NvHTTP> requests = mockConstruction(NvHTTP.class, (http, construction) -> {
                assertEquals(pc.activeAddress, construction.arguments().get(0));
                assertEquals(pc.httpsPort, construction.arguments().get(1));
                assertEquals(offset, construction.arguments().get(5));
                when(http.getBoxArt(any(), anyLong())).thenReturn(new ByteArrayInputStream(data));
            }); InputStream cover = loader.getBitmapStream(new LoaderTuple(pc, new NvApp("Desktop", null, 1, false)))) {
                assertNotNull(cover);
                assertArrayEquals(data, cover.readAllBytes());
                assertEquals(1, requests.constructed().size());
            }
        }
    }

    @Test
    public void prefetchSkipsFailedCoversAndKeepsFetching() throws Exception {
        Context context = ApplicationProvider.getApplicationContext();
        DiskAssetLoader disk = new DiskAssetLoader(context);
        ComputerDetails pc = new ComputerDetails();
        pc.uuid = "prefetch-native";
        NvApp unavailable = new NvApp("Missing", null, 1, false);
        NvApp desktop = new NvApp("Desktop", null, 2, false);
        NvHTTP http = mock(NvHTTP.class);
        when(http.getBoxArt(eq(unavailable), anyLong())).thenThrow(new IOException("unavailable"));
        when(http.getBoxArt(eq(desktop), anyLong())).thenReturn(new ByteArrayInputStream(new byte[]{2, 3}));
        assertTrue(NetworkAssetLoader.prefetchBoxArt(disk, pc, List.of(unavailable, desktop), http));
        assertFalse(disk.getFile(pc.uuid, 1).isFile());
        assertTrue(disk.getFile(pc.uuid, 2).isFile());
    }
}
