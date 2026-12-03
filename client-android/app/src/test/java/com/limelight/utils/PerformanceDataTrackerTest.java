package com.limelight.utils;

import org.junit.Test;

import static org.junit.Assert.assertEquals;

public class PerformanceDataTrackerTest {
    @Test
    public void formatsTheConfiguredKbpsAndFractionalFrameRate() {
        assertEquals("12.5", PerformanceDataTracker.formatBitrateMbps(12_500));
        assertEquals("10", PerformanceDataTracker.formatBitrateMbps(10_000));
        assertEquals("12.501", PerformanceDataTracker.formatBitrateMbps(12_501));
        assertEquals("59.94", PerformanceDataTracker.formatFrameRate(59.94f));
    }
}
