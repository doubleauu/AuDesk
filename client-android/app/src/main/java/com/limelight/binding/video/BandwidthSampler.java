package com.limelight.binding.video;

import java.util.Locale;

final class BandwidthSampler {
    private Object lastSource;
    private long lastNetDataNum = -1;
    private long lastNetDataTimestampMs;

    double sample(Object source, long currentBytes, long nowMs) {
        double rate = source == lastSource
                ? computeBytesPerSecond(currentBytes, lastNetDataNum, nowMs - lastNetDataTimestampMs)
                : -1;
        lastSource = source;
        lastNetDataNum = currentBytes;
        lastNetDataTimestampMs = nowMs;
        return rate;
    }

    static double computeBytesPerSecond(long currentBytes, long previousBytes, long deltaMs) {
        if (deltaMs <= 0 || previousBytes < 0 || currentBytes < previousBytes) return -1;
        return (currentBytes - previousBytes) * 1000.0 / deltaMs;
    }

    static String format(double bytesPerSecond) {
        if (bytesPerSecond >= 1024 * 1024) {
            return String.format(Locale.US, "%.2f MiB/s", bytesPerSecond / (1024 * 1024));
        }
        return String.format(Locale.US, "%.2f KiB/s", bytesPerSecond / 1024);
    }
}
