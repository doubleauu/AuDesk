package com.limelight.nvstream;

import com.limelight.BuildConfig;

import org.junit.Test;

import static org.junit.Assume.assumeTrue;

public class ApolloP2PNativeBindingsTest {
    @Test
    public void genericApkResolvesCallsAgainstTheGeneratedAar() throws ReflectiveOperationException {
        assumeTrue(BuildConfig.AUDESK_PUBLIC_UPDATES);
        new ApolloP2P.NativeBindings();
    }
}
