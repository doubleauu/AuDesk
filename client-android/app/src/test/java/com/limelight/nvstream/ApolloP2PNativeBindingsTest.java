package com.limelight.nvstream;

import com.limelight.BuildConfig;

import org.junit.Test;

import static org.junit.Assert.assertTrue;
import static org.junit.Assume.assumeTrue;

public class ApolloP2PNativeBindingsTest {
    @Test
    public void apkResolvesOriginalAndCursorCallsAgainstTheGeneratedAar() throws ReflectiveOperationException {
        assumeTrue(BuildConfig.AUDESK_P2P_BINDINGS);
        assertTrue(new ApolloP2P.NativeBindings().supportsCursor());
    }
}
