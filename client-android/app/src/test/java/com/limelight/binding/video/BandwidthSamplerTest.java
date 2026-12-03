package com.limelight.binding.video;

import org.junit.Test;

import static org.junit.Assert.assertEquals;

public class BandwidthSamplerTest {
    @Test
    public void samplesUseActualElapsedTimeAndAcceptAZeroBaseline() {
        BandwidthSampler sampler = new BandwidthSampler();
        Object source = new Object();
        assertEquals(-1, sampler.sample(source, 0, 1000), 0);
        assertEquals(1024, sampler.sample(source, 1536, 2500), 0);
        assertEquals(0, sampler.sample(source, 1536, 3650), 0);
        assertEquals("1.00 KiB/s", BandwidthSampler.format(1024));
        assertEquals("1.50 MiB/s", BandwidthSampler.format(1572864));
    }

    @Test
    public void sourceChangesAndCounterResetsStartNewSampleWindows() {
        BandwidthSampler sampler = new BandwidthSampler();
        Object uid = new Object();
        Object bridge = new Object();
        sampler.sample(uid, 16_000, 1000);
        assertEquals(-1, sampler.sample(bridge, 250, 2000), 0);
        assertEquals(500, sampler.sample(bridge, 750, 3000), 0);
        assertEquals(-1, sampler.sample(bridge, 25, 4000), 0);
        assertEquals(-1, sampler.sample(bridge, -1, 5000), 0);
        assertEquals(-1, sampler.sample(bridge, 250, 6000), 0);
        assertEquals(-1, BandwidthSampler.computeBytesPerSecond(100, 50, 0), 0);
        assertEquals(-1, BandwidthSampler.computeBytesPerSecond(100, 50, -1), 0);
    }
}
