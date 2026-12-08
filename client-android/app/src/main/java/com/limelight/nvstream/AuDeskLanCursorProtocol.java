package com.limelight.nvstream;

import com.limelight.binding.input.cursor.SoftCursorShape;

import java.nio.ByteBuffer;
import java.nio.ByteOrder;
import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.security.MessageDigest;
import java.util.Arrays;

import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;

/**
 * Byte-for-byte Java implementation of protocol/lan_cursor.go:
 * RFC 5869 HKDF-SHA256 directional subkeys + authenticated UDP frames over port 49017.
 */
public final class AuDeskLanCursorProtocol {
    static final int VERSION = 1;
    static final int CONTROL_SIZE = 69;
    static final int SNAPSHOT_SIZE = 64;

    static final byte[] MAGIC_SUB = "LCS1".getBytes(StandardCharsets.US_ASCII);
    static final byte[] MAGIC_CHALLENGE = "LCC1".getBytes(StandardCharsets.US_ASCII);
    static final byte[] MAGIC_CONFIRM = "LCK1".getBytes(StandardCharsets.US_ASCII);
    static final byte[] MAGIC_RENEW = "LCR1".getBytes(StandardCharsets.US_ASCII);
    static final byte[] MAGIC_STOP = "LCX1".getBytes(StandardCharsets.US_ASCII);
    static final byte[] MAGIC_SNAPSHOT = "LCU1".getBytes(StandardCharsets.US_ASCII);

    private static final byte[] SALT = "audesk-lan-cursor-v1".getBytes(StandardCharsets.US_ASCII);
    private static final byte[] KEY_ID_TAG = "audesk-lan-keyid-v1".getBytes(StandardCharsets.US_ASCII);
    private static final byte[] INFO_C2H = new byte[]{'c', '2', 'h', 0x01};
    private static final byte[] INFO_H2C = new byte[]{'h', '2', 'c', 0x01};

    private AuDeskLanCursorProtocol() {}

    public static final class Keys {
        public final byte[] keyId; // 8 bytes
        public final byte[] c2h;   // 32 bytes
        public final byte[] h2c;   // 32 bytes

        Keys(byte[] keyId, byte[] c2h, byte[] h2c) {
            this.keyId = keyId;
            this.c2h = c2h;
            this.h2c = h2c;
        }
    }

    public static final class Challenge {
        public final byte[] clientNonce; // 16 bytes
        public final byte[] leaseId;     // 8 bytes

        Challenge(byte[] clientNonce, byte[] leaseId) {
            this.clientNonce = clientNonce;
            this.leaseId = leaseId;
        }
    }

    public static final class Snapshot {
        public final byte[] leaseId; // 8 bytes
        public final long generation;
        public final long seq;
        public final boolean visible;
        public final int shapeId;

        Snapshot(byte[] leaseId, long generation, long seq, boolean visible, int shapeId) {
            this.leaseId = leaseId;
            this.generation = generation;
            this.seq = seq;
            this.visible = visible;
            this.shapeId = shapeId;
        }
    }

    /** Mutable holder reused by the UDP worker to decode snapshots with zero per-frame allocation. */
    static final class DecodedSnapshot {
        long generation;
        long seq;
        boolean visible;
        int shapeId;
    }

    /**
     * Single-thread reusable HMAC codec bound to one Keys epoch.
     * Eliminates per-packet Mac.getInstance/init and tag-array allocations on the 30Hz hot path.
     */
    static final class Codec {
        final Keys keys;
        private final Mac c2hMac;
        private final Mac h2cMac;
        private final byte[] macScratch = new byte[32];

        Codec(Keys keys) throws GeneralSecurityException {
            this.keys = keys;
            this.c2hMac = Mac.getInstance("HmacSHA256");
            this.c2hMac.init(new SecretKeySpec(keys.c2h, "HmacSHA256"));
            this.h2cMac = Mac.getInstance("HmacSHA256");
            this.h2cMac.init(new SecretKeySpec(keys.h2c, "HmacSHA256"));
        }

        void encodeSubInto(byte[] clientNonce, byte[] dst) throws GeneralSecurityException {
            if (clientNonce == null || clientNonce.length != 16 || dst == null || dst.length < CONTROL_SIZE) {
                throw new IllegalArgumentException("invalid sub buffer");
            }
            System.arraycopy(MAGIC_SUB, 0, dst, 0, 4);
            dst[4] = VERSION;
            System.arraycopy(keys.keyId, 0, dst, 5, 8);
            System.arraycopy(clientNonce, 0, dst, 13, 16);
            Arrays.fill(dst, 29, 37, (byte) 0);
            signWithMac(c2hMac, dst, 37);
        }

        void encodeConfirmInto(byte[] clientNonce, byte[] leaseId, byte[] dst) throws GeneralSecurityException {
            if (clientNonce == null || clientNonce.length != 16 || leaseId == null || leaseId.length != 8 ||
                    dst == null || dst.length < CONTROL_SIZE) {
                throw new IllegalArgumentException("invalid confirm buffer");
            }
            System.arraycopy(MAGIC_CONFIRM, 0, dst, 0, 4);
            dst[4] = VERSION;
            System.arraycopy(keys.keyId, 0, dst, 5, 8);
            System.arraycopy(clientNonce, 0, dst, 13, 16);
            System.arraycopy(leaseId, 0, dst, 29, 8);
            signWithMac(c2hMac, dst, 37);
        }

        void encodeLeaseControlInto(byte[] magic, byte[] leaseId, long clientSeq, byte[] dst)
                throws GeneralSecurityException {
            if (leaseId == null || leaseId.length != 8 || clientSeq <= 0 ||
                    dst == null || dst.length < CONTROL_SIZE) {
                throw new IllegalArgumentException("invalid lease control buffer");
            }
            System.arraycopy(magic, 0, dst, 0, 4);
            dst[4] = VERSION;
            System.arraycopy(keys.keyId, 0, dst, 5, 8);
            System.arraycopy(leaseId, 0, dst, 13, 8);
            putBigEndianLong(dst, 21, clientSeq);
            Arrays.fill(dst, 29, 37, (byte) 0);
            signWithMac(c2hMac, dst, 37);
        }

        Challenge decodeChallenge(byte[] raw, int length) throws GeneralSecurityException {
            if (raw == null || length != CONTROL_SIZE || !matchesMagic(raw, MAGIC_CHALLENGE) || raw[4] != VERSION) {
                return null;
            }
            if (!constantTimeSliceEquals(raw, 5, keys.keyId, 0, 8)) {
                return null;
            }
            if (!verifyWithMac(h2cMac, raw, 37, macScratch)) {
                return null;
            }
            return new Challenge(Arrays.copyOfRange(raw, 13, 29), Arrays.copyOfRange(raw, 29, 37));
        }

        boolean decodeSnapshotForLease(byte[] raw, int length, byte[] expectedLeaseId, DecodedSnapshot out)
                throws GeneralSecurityException {
            if (raw == null || length != SNAPSHOT_SIZE || expectedLeaseId == null || expectedLeaseId.length != 8 ||
                    !matchesMagic(raw, MAGIC_SNAPSHOT) || raw[4] != VERSION) {
                return false;
            }
            if (!constantTimeSliceEquals(raw, 5, expectedLeaseId, 0, 8)) {
                return false;
            }
            if (!verifyWithMac(h2cMac, raw, 32, macScratch)) {
                return false;
            }
            int visByte = raw[29] & 0xff;
            if (visByte > 1) {
                return false;
            }
            long generation = getBigEndianLong(raw, 13);
            long seq = getBigEndianLong(raw, 21);
            if (generation <= 0 || seq <= 0) {
                return false;
            }
            boolean visible = visByte == 1;
            int shapeId = ((raw[30] & 0xff) << 8) | (raw[31] & 0xff);
            if (shapeId == 0) {
                if (!visible) {
                    return false;
                }
            } else {
                SoftCursorShape mapped = SoftCursorShape.fromWindowsCursorId(shapeId);
                if (mapped.windowsCursorId != shapeId) {
                    return false;
                }
            }
            out.generation = generation;
            out.seq = seq;
            out.visible = visible;
            out.shapeId = shapeId;
            return true;
        }
    }

    private static void signWithMac(Mac mac, byte[] pkt, int payloadLen) throws GeneralSecurityException {
        mac.update(pkt, 0, payloadLen);
        mac.doFinal(pkt, payloadLen);
    }

    private static boolean verifyWithMac(Mac mac, byte[] pkt, int payloadLen, byte[] scratch)
            throws GeneralSecurityException {
        mac.update(pkt, 0, payloadLen);
        mac.doFinal(scratch, 0);
        return constantTimeSliceEquals(scratch, 0, pkt, payloadLen, 32);
    }

    private static long getBigEndianLong(byte[] b, int off) {
        return ((long) (b[off] & 0xff) << 56)
                | ((long) (b[off + 1] & 0xff) << 48)
                | ((long) (b[off + 2] & 0xff) << 40)
                | ((long) (b[off + 3] & 0xff) << 32)
                | ((long) (b[off + 4] & 0xff) << 24)
                | ((long) (b[off + 5] & 0xff) << 16)
                | ((long) (b[off + 6] & 0xff) << 8)
                | ((long) (b[off + 7] & 0xff));
    }

    private static void putBigEndianLong(byte[] b, int off, long v) {
        b[off] = (byte) (v >>> 56);
        b[off + 1] = (byte) (v >>> 48);
        b[off + 2] = (byte) (v >>> 40);
        b[off + 3] = (byte) (v >>> 32);
        b[off + 4] = (byte) (v >>> 24);
        b[off + 5] = (byte) (v >>> 16);
        b[off + 6] = (byte) (v >>> 8);
        b[off + 7] = (byte) v;
    }

    public static Keys deriveKeys(byte[] probeKey) throws GeneralSecurityException {
        if (probeKey == null || probeKey.length != 32) {
            throw new IllegalArgumentException("probeKey must be 32 bytes");
        }
        MessageDigest sha256 = MessageDigest.getInstance("SHA-256");
        sha256.update(KEY_ID_TAG);
        sha256.update(probeKey);
        byte[] keyId = Arrays.copyOf(sha256.digest(), 8);

        byte[] prk = hmacSha256(SALT, probeKey);
        byte[] c2h = hmacSha256(prk, INFO_C2H);
        byte[] h2c = hmacSha256(prk, INFO_H2C);
        return new Keys(keyId, c2h, h2c);
    }

    public static byte[] encodeSub(Keys keys, byte[] clientNonce) throws GeneralSecurityException {
        if (clientNonce == null || clientNonce.length != 16) {
            throw new IllegalArgumentException("clientNonce must be 16 bytes");
        }
        byte[] pkt = new byte[CONTROL_SIZE];
        System.arraycopy(MAGIC_SUB, 0, pkt, 0, 4);
        pkt[4] = VERSION;
        System.arraycopy(keys.keyId, 0, pkt, 5, 8);
        System.arraycopy(clientNonce, 0, pkt, 13, 16);
        // pkt[29..36] reserved zero
        signInto(keys.c2h, pkt, 37);
        return pkt;
    }

    public static Challenge decodeChallenge(byte[] raw, int length, Keys keys) throws GeneralSecurityException {
        if (raw == null || length != CONTROL_SIZE || !matchesMagic(raw, MAGIC_CHALLENGE) || raw[4] != VERSION) {
            return null;
        }
        if (!constantTimeSliceEquals(raw, 5, keys.keyId, 0, 8)) {
            return null;
        }
        if (!verifyMac(keys.h2c, raw, 37)) {
            return null;
        }
        byte[] nonce = Arrays.copyOfRange(raw, 13, 29);
        byte[] leaseId = Arrays.copyOfRange(raw, 29, 37);
        return new Challenge(nonce, leaseId);
    }

    public static byte[] encodeConfirm(Keys keys, byte[] clientNonce, byte[] leaseId) throws GeneralSecurityException {
        if (clientNonce == null || clientNonce.length != 16 || leaseId == null || leaseId.length != 8) {
            throw new IllegalArgumentException("invalid confirm parameters");
        }
        byte[] pkt = new byte[CONTROL_SIZE];
        System.arraycopy(MAGIC_CONFIRM, 0, pkt, 0, 4);
        pkt[4] = VERSION;
        System.arraycopy(keys.keyId, 0, pkt, 5, 8);
        System.arraycopy(clientNonce, 0, pkt, 13, 16);
        System.arraycopy(leaseId, 0, pkt, 29, 8);
        signInto(keys.c2h, pkt, 37);
        return pkt;
    }

    public static byte[] encodeRenew(Keys keys, byte[] leaseId, long clientSeq) throws GeneralSecurityException {
        return encodeLeaseControl(MAGIC_RENEW, keys, leaseId, clientSeq);
    }

    public static byte[] encodeStop(Keys keys, byte[] leaseId, long clientSeq) throws GeneralSecurityException {
        return encodeLeaseControl(MAGIC_STOP, keys, leaseId, clientSeq);
    }

    private static byte[] encodeLeaseControl(byte[] magic, Keys keys, byte[] leaseId, long clientSeq)
            throws GeneralSecurityException {
        if (leaseId == null || leaseId.length != 8 || clientSeq <= 0) {
            throw new IllegalArgumentException("invalid lease control parameters");
        }
        byte[] pkt = new byte[CONTROL_SIZE];
        System.arraycopy(magic, 0, pkt, 0, 4);
        pkt[4] = VERSION;
        System.arraycopy(keys.keyId, 0, pkt, 5, 8);
        System.arraycopy(leaseId, 0, pkt, 13, 8);
        ByteBuffer.wrap(pkt, 21, 8).order(ByteOrder.BIG_ENDIAN).putLong(clientSeq);
        // pkt[29..36] reserved zero
        signInto(keys.c2h, pkt, 37);
        return pkt;
    }

    public static Snapshot decodeSnapshot(byte[] raw, int length, Keys keys) throws GeneralSecurityException {
        if (raw == null || length != SNAPSHOT_SIZE || !matchesMagic(raw, MAGIC_SNAPSHOT) || raw[4] != VERSION) {
            return null;
        }
        if (!verifyMac(keys.h2c, raw, 32)) {
            return null;
        }
        int visByte = raw[29] & 0xff;
        if (visByte > 1) {
            return null;
        }
        ByteBuffer bb = ByteBuffer.wrap(raw).order(ByteOrder.BIG_ENDIAN);
        long generation = bb.getLong(13);
        long seq = bb.getLong(21);
        if (generation <= 0 || seq <= 0) {
            return null;
        }
        boolean visible = visByte == 1;
        int shapeId = bb.getShort(30) & 0xffff;
        if (shapeId == 0) {
            if (!visible) {
                return null;
            }
        } else {
            SoftCursorShape mapped = SoftCursorShape.fromWindowsCursorId(shapeId);
            if (mapped.windowsCursorId != shapeId) {
                return null;
            }
        }
        byte[] leaseId = Arrays.copyOfRange(raw, 5, 13);
        return new Snapshot(leaseId, generation, seq, visible, shapeId);
    }

    static byte[] encodeSnapshotForTest(Keys keys, byte[] leaseId, long generation, long seq,
                                        boolean visible, int shapeId) throws GeneralSecurityException {
        byte[] pkt = new byte[SNAPSHOT_SIZE];
        System.arraycopy(MAGIC_SNAPSHOT, 0, pkt, 0, 4);
        pkt[4] = VERSION;
        System.arraycopy(leaseId, 0, pkt, 5, 8);
        ByteBuffer bb = ByteBuffer.wrap(pkt).order(ByteOrder.BIG_ENDIAN);
        bb.putLong(13, generation);
        bb.putLong(21, seq);
        pkt[29] = (byte) (visible ? 1 : 0);
        bb.putShort(30, (short) shapeId);
        signInto(keys.h2c, pkt, 32);
        return pkt;
    }

    private static byte[] hmacSha256(byte[] key, byte[] data) throws GeneralSecurityException {
        Mac mac = Mac.getInstance("HmacSHA256");
        mac.init(new SecretKeySpec(key, "HmacSHA256"));
        return mac.doFinal(data);
    }

    private static void signInto(byte[] key, byte[] pkt, int payloadLen) throws GeneralSecurityException {
        Mac mac = Mac.getInstance("HmacSHA256");
        mac.init(new SecretKeySpec(key, "HmacSHA256"));
        mac.update(pkt, 0, payloadLen);
        byte[] tag = mac.doFinal();
        System.arraycopy(tag, 0, pkt, payloadLen, 32);
    }

    private static boolean verifyMac(byte[] key, byte[] pkt, int payloadLen) throws GeneralSecurityException {
        Mac mac = Mac.getInstance("HmacSHA256");
        mac.init(new SecretKeySpec(key, "HmacSHA256"));
        mac.update(pkt, 0, payloadLen);
        byte[] expected = mac.doFinal();
        byte[] actual = Arrays.copyOfRange(pkt, payloadLen, payloadLen + 32);
        return MessageDigest.isEqual(expected, actual);
    }

    private static boolean matchesMagic(byte[] raw, byte[] magic) {
        return raw[0] == magic[0] && raw[1] == magic[1] && raw[2] == magic[2] && raw[3] == magic[3];
    }

    private static boolean constantTimeSliceEquals(byte[] a, int aOff, byte[] b, int bOff, int len) {
        int diff = 0;
        for (int i = 0; i < len; i++) {
            diff |= (a[aOff + i] ^ b[bOff + i]);
        }
        return diff == 0;
    }

    public static String toHex(byte[] bytes) {
        char[] hex = "0123456789abcdef".toCharArray();
        char[] out = new char[bytes.length * 2];
        for (int i = 0; i < bytes.length; i++) {
            int v = bytes[i] & 0xff;
            out[i * 2] = hex[v >>> 4];
            out[i * 2 + 1] = hex[v & 0x0f];
        }
        return new String(out);
    }
}
