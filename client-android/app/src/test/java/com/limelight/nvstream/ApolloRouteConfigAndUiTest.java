package com.limelight.nvstream;

import android.content.Context;
import android.content.SharedPreferences;
import android.view.LayoutInflater;
import android.view.View;

import androidx.appcompat.view.ContextThemeWrapper;
import androidx.preference.CheckBoxPreference;
import androidx.preference.ListPreference;
import androidx.preference.PreferenceCategory;
import androidx.preference.PreferenceManager;
import androidx.preference.PreferenceScreen;
import androidx.test.core.app.ApplicationProvider;

import com.google.android.material.floatingactionbutton.ExtendedFloatingActionButton;
import com.limelight.R;
import com.limelight.nvstream.ApolloRouteSelector.RouteMode;
import com.limelight.preferences.PreferenceConfiguration;
import com.limelight.profiles.ProfilesManager;
import com.limelight.profiles.SettingsProfile;
import com.limelight.shadows.ShadowGameManager;
import com.limelight.shadows.ShadowMoonBridge;
import com.limelight.utils.ServerHelper;

import org.junit.After;
import org.junit.Before;
import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;

import java.util.Collections;
import java.util.HashMap;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.atomic.AtomicInteger;

import static com.limelight.preferences.PreferenceConfiguration.APOLLO_ROUTE_FALLBACK_PREF_STRING;
import static com.limelight.preferences.PreferenceConfiguration.APOLLO_ROUTE_MODE_PREF_STRING;
import static org.junit.Assert.*;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33, shadows = {ShadowMoonBridge.class, ShadowGameManager.class})
public class ApolloRouteConfigAndUiTest {
    private Context context;
    private SharedPreferences prefs;
    private ProfilesManager profiles;
    private SettingsProfile testProfile;

    @Before
    public void setUp() {
        context = ApplicationProvider.getApplicationContext();
        prefs = PreferenceManager.getDefaultSharedPreferences(context);
        prefs.edit().remove(APOLLO_ROUTE_MODE_PREF_STRING).remove(APOLLO_ROUTE_FALLBACK_PREF_STRING).apply();
        profiles = ProfilesManager.getInstance();
        profiles.setActive(null);
    }

    @After
    public void tearDown() {
        if (testProfile != null) profiles.delete(testProfile.getUuid());
    }

    @Test
    public void routePreferencesUseDefaultsAndReadPersistedOverrides() {
        PreferenceConfiguration config = PreferenceConfiguration.readPreferences(context);
        assertEquals("auto", config.apolloRouteMode);
        assertTrue(config.apolloRouteFallback);

        prefs.edit().putString(APOLLO_ROUTE_MODE_PREF_STRING, "relay_v6")
                .putBoolean(APOLLO_ROUTE_FALLBACK_PREF_STRING, false).apply();
        config = PreferenceConfiguration.readPreferences(context);
        assertEquals("relay_v6", config.apolloRouteMode);
        assertFalse(config.apolloRouteFallback);
    }

    @Test
    public void quickSwitchUpdatesDefaultPreferencesAndActiveProfileOverride() {
        prefs.edit().putString(APOLLO_ROUTE_MODE_PREF_STRING, "auto").apply();
        Map<String, Object> options = new HashMap<>();
        options.put(APOLLO_ROUTE_MODE_PREF_STRING, "p2p");
        options.put(APOLLO_ROUTE_FALLBACK_PREF_STRING, false);
        activateProfile(options);
        assertEquals("p2p", PreferenceConfiguration.readPreferences(context).apolloRouteMode);

        AtomicInteger profileUpdates = new AtomicInteger();
        ProfilesManager.ProfileChangeListener listener = profileUpdates::incrementAndGet;
        profiles.addListener(listener);
        try {
            PreferenceConfiguration.saveApolloRouteMode(context, "relay_v4");
            assertEquals(1, profileUpdates.get());
            assertEquals("relay_v4", prefs.getString(APOLLO_ROUTE_MODE_PREF_STRING, null));
            assertEquals("relay_v4", profiles.getActive().getOptions().get(APOLLO_ROUTE_MODE_PREF_STRING));
            PreferenceConfiguration config = PreferenceConfiguration.readPreferences(context);
            assertEquals("relay_v4", config.apolloRouteMode);
            assertFalse(config.apolloRouteFallback);

            PreferenceConfiguration.saveApolloRouteMode(context, "invalid");
            assertEquals("auto", prefs.getString(APOLLO_ROUTE_MODE_PREF_STRING, null));
            assertEquals("auto", PreferenceConfiguration.readPreferences(context).apolloRouteMode);
        } finally {
            profiles.removeListener(listener);
        }
    }

    @Test
    public void quickSwitchLeavesProfileWithoutModeOverrideUsingDefaultPreferences() {
        activateProfile(Collections.singletonMap(APOLLO_ROUTE_FALLBACK_PREF_STRING, false));
        PreferenceConfiguration.saveApolloRouteMode(context, "direct");
        assertEquals("direct", PreferenceConfiguration.readPreferences(context).apolloRouteMode);
        assertFalse(profiles.getActive().getOptions().containsKey(APOLLO_ROUTE_MODE_PREF_STRING));
    }

    private void activateProfile(Map<String, Object> options) {
        testProfile = new SettingsProfile(UUID.randomUUID(), "Apollo test", 0, 0, options);
        profiles.add(testProfile);
        profiles.setActive(testProfile.getUuid());
    }

    @Test
    public void fallbackToOriginalAddressRequiresAvailabilityAndAnEligibleMode() {
        assertTrue(ServerHelper.canFallbackToOriginalAddress(RouteMode.AUTO, true, true));
        assertTrue(ServerHelper.canFallbackToOriginalAddress(RouteMode.AUTO, false, true));
        assertFalse(ServerHelper.canFallbackToOriginalAddress(RouteMode.AUTO, false, false));
        assertFalse(ServerHelper.canFallbackToOriginalAddress(RouteMode.AUTO, true, false));
        assertFalse(ServerHelper.canFallbackToOriginalAddress(RouteMode.DIRECT, true, true));
        for (RouteMode preferred : new RouteMode[]{
                RouteMode.RELAY_IPV6, RouteMode.RELAY_IPV4}) {
            assertTrue(ServerHelper.canFallbackToOriginalAddress(preferred, true, true));
            assertFalse(ServerHelper.canFallbackToOriginalAddress(preferred, false, true));
            assertFalse(ServerHelper.canFallbackToOriginalAddress(preferred, true, false));
            assertFalse(ServerHelper.canFallbackToOriginalAddress(preferred, false, false));
        }
    }

    @Test
    public void appViewInflatesWithRouteButtonHiddenAndMatchingChoiceLabels() {
        Context themed = new ContextThemeWrapper(context, R.style.AppTheme);
        View root = LayoutInflater.from(themed).inflate(R.layout.activity_app_view, null);
        ExtendedFloatingActionButton button = root.findViewById(R.id.routeModeButton);
        assertNotNull(button);
        assertEquals(View.GONE, button.getVisibility());
        assertEquals(themed.getString(R.string.title_apollo_route_mode), button.getContentDescription());

        String[] values = themed.getResources().getStringArray(R.array.apollo_route_mode_values);
        assertArrayEquals(new String[]{"auto", "direct", "p2p", "relay_v6", "relay_v4"}, values);
        assertEquals(values.length, themed.getResources().getStringArray(R.array.apollo_route_mode_names).length);
        assertEquals(values.length, themed.getResources().getStringArray(R.array.apollo_route_button_labels).length);
    }

    @Test
    public void routeControlsAreWiredToGeneralSettingsWithTheSameDefaults() {
        Context themed = new ContextThemeWrapper(context, R.style.SettingsTheme);
        PreferenceManager manager = new PreferenceManager(themed);
        PreferenceScreen screen = manager.inflateFromResource(themed, R.xml.preferences, null);
        PreferenceCategory general = screen.findPreference("category_general_settings");
        assertNotNull(general);
        ListPreference mode = general.findPreference(APOLLO_ROUTE_MODE_PREF_STRING);
        CheckBoxPreference fallback = general.findPreference(APOLLO_ROUTE_FALLBACK_PREF_STRING);
        assertNotNull(mode);
        assertNotNull(fallback);
        assertEquals("auto", mode.getValue());
        assertTrue(fallback.isChecked());
        assertArrayEquals(themed.getResources().getStringArray(R.array.apollo_route_mode_values), mode.getEntryValues());
    }
}
