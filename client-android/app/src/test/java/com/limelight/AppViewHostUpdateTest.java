package com.limelight;

import com.limelight.grid.AppGridAdapter;
import com.limelight.nvstream.http.ComputerDetails;
import com.limelight.nvstream.http.PairingManager;

import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.Robolectric;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;
import org.robolectric.util.ReflectionHelpers;

import static org.junit.Assert.assertTrue;
import static org.mockito.Mockito.*;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33)
public class AppViewHostUpdateTest {
    @Test
    public void capabilitiesAndCoversUpdateEvenWhenApplistAndRunningGameAreUnchanged() {
        AppView activity = Robolectric.buildActivity(AppView.class).get();
        ComputerDetails displayed = new ComputerDetails();
        AppGridAdapter grid = mock(AppGridAdapter.class);
        ReflectionHelpers.setField(activity, "computer", displayed);
        ReflectionHelpers.setField(activity, "appGridAdapter", grid);
        ReflectionHelpers.setField(activity, "lastRawApplist", "cached app list");

        ComputerDetails synced = new ComputerDetails();
        synced.state = ComputerDetails.State.ONLINE;
        synced.pairState = PairingManager.PairState.PAIRED;
        synced.rawAppList = "cached app list";
        synced.httpsServerInfoSynced = true;
        synced.vDisplaySupported = true;
        synced.vDisplayDriverReady = true;

        activity.applyComputerUpdate(synced);
        assertTrue(displayed.httpsServerInfoSynced);
        assertTrue(displayed.vDisplaySupported);
        assertTrue(displayed.vDisplayDriverReady);
        verifyNoInteractions(grid);

        synced.boxArtRevision++;
        activity.applyComputerUpdate(synced);
        activity.applyComputerUpdate(synced);
        verify(grid).notifyDataSetChanged();
        verifyNoMoreInteractions(grid);
    }
}
