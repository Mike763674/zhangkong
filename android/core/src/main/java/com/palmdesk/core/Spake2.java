package com.palmdesk.core;

import java.math.BigInteger;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.SecureRandom;

import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;

/**
 * The phone's side of pairing: SPAKE2 over P-256 with SHA-256, byte for byte
 * what the PC does in internal/pake (see there for why). The phone and the PC
 * both know the pairing code; they end up with two confirmations, one to send
 * and one to check, that only come out the same when both used the same code
 * and the same context (who they are and their long-term public keys). The
 * server that carries the two messages learns nothing about the code.
 *
 * Plain Java with BigInteger, so that it can be checked against the PC's
 * implementation off the phone (tools/testing/Spake2Check.java).
 */
public final class Spake2 {
    private static final BigInteger P = new BigInteger("ffffffff00000001000000000000000000000000ffffffffffffffffffffffff", 16);
    private static final BigInteger ORDER = new BigInteger("ffffffff00000000ffffffffffffffffbce6faada7179e84f3b9cac2fc632551", 16);
    private static final BigInteger A = P.subtract(BigInteger.valueOf(3));
    private static final BigInteger B = new BigInteger("5ac635d8aa3a93e7b3ebbd55769886bc651d06b0cc53b0f63bce3c3e27d2604b", 16);
    private static final BigInteger[] G = {
        new BigInteger("6b17d1f2e12c4247f8bce6e563a440f277037d812deb33a0f4a13945d898c296", 16),
        new BigInteger("4fe342e2fe1a7f9b8ee7eb4a7c0f9e162bce33576b315ececbb6406837bf51f5", 16)};
    // The masking points, as internal/pake derives them (TestConstants).
    private static final BigInteger[] M = {
        new BigInteger("4bbfdc20967d5c7472026595d021640965d94458042c5095dcc78c618d425689", 16),
        new BigInteger("1928e32522f5c1359dc3e011b7a5b7759d8f5e91bf0af68cc7898dcdfb14aca8", 16)};
    private static final BigInteger[] N = {
        new BigInteger("4567caad613fc408c43de35c6023b75bd83aa6811891bd5804518dea98b833b1", 16),
        new BigInteger("5a3d4703c726fdba753c5b2ac754333f9ec15894a122c8bc922eb9a280c872e0", 16)};

    private final BigInteger w;
    private final BigInteger k;
    private final byte[] mine;

    /** What the phone sends on (phoneConfirm) and what the PC must have sent (pcConfirm). */
    public static final class Keys {
        public final byte[] phoneConfirm;
        public final byte[] pcConfirm;

        Keys(byte[] phoneConfirm, byte[] pcConfirm) {
            this.phoneConfirm = phoneConfirm;
            this.pcConfirm = pcConfirm;
        }
    }

    /** Begins an exchange for a pairing code. */
    public Spake2(String code) throws Exception {
        this(code, new BigInteger(320, new SecureRandom()).mod(ORDER.subtract(BigInteger.ONE)).add(BigInteger.ONE));
    }

    /** With a chosen number instead of a random one: for checks only. */
    Spake2(String code, BigInteger k) throws Exception {
        byte[] h = MessageDigest.getInstance("SHA-256").digest(("palmdesk-pair-v2:" + code).getBytes(StandardCharsets.UTF_8));
        this.w = new BigInteger(1, h).mod(ORDER);
        this.k = k;
        this.mine = encode(add(mul(G, k), mul(M, w)));
    }

    /** The message for the PC (65 bytes). */
    public byte[] message() {
        return mine.clone();
    }

    /** Takes the PC's message and the context both sides must agree on. */
    public Keys finish(byte[] theirs, byte[] context) throws Exception {
        BigInteger[] other = decode(theirs);
        BigInteger[] masked = mul(N, w);
        BigInteger[] shared = mul(add(other, new BigInteger[] {masked[0], P.subtract(masked[1])}), k);
        if (shared == null) throw new IllegalArgumentException("no shared point");
        MessageDigest d = MessageDigest.getInstance("SHA-256");
        byte[][] parts = {"palmdesk-pair-v2".getBytes(StandardCharsets.UTF_8), context, mine, theirs, encode(shared), fixed(w)};
        for (byte[] part : parts) {
            byte[] len = new byte[8];
            long n = part.length;
            for (int i = 0; i < 8; i++) len[i] = (byte) (n >>> (8 * i));
            d.update(len);
            d.update(part);
        }
        byte[] tt = d.digest();
        return new Keys(mac(tt, "phone confirms"), mac(tt, "PC confirms"));
    }

    /** Compares a confirmation received with the one expected, in constant time. */
    public static boolean check(byte[] got, byte[] want) {
        return got != null && want != null && want.length > 0 && MessageDigest.isEqual(got, want);
    }

    private static byte[] mac(byte[] key, String label) throws Exception {
        Mac m = Mac.getInstance("HmacSHA256");
        m.init(new SecretKeySpec(key, "HmacSHA256"));
        return m.doFinal(label.getBytes(StandardCharsets.UTF_8));
    }

    private static byte[] fixed(BigInteger v) {
        byte[] b = v.toByteArray();
        byte[] out = new byte[32];
        int n = Math.min(b.length, 32);
        System.arraycopy(b, b.length - n, out, 32 - n, n);
        return out;
    }

    private static byte[] encode(BigInteger[] p) {
        byte[] out = new byte[65];
        out[0] = 4;
        System.arraycopy(fixed(p[0]), 0, out, 1, 32);
        System.arraycopy(fixed(p[1]), 0, out, 33, 32);
        return out;
    }

    private static BigInteger[] decode(byte[] b) {
        if (b == null || b.length != 65 || b[0] != 4) throw new IllegalArgumentException("not a point");
        byte[] xb = new byte[32];
        byte[] yb = new byte[32];
        System.arraycopy(b, 1, xb, 0, 32);
        System.arraycopy(b, 33, yb, 0, 32);
        BigInteger x = new BigInteger(1, xb);
        BigInteger y = new BigInteger(1, yb);
        if (x.compareTo(P) >= 0 || y.compareTo(P) >= 0) throw new IllegalArgumentException("not a point");
        BigInteger right = x.multiply(x).add(A).multiply(x).add(B).mod(P);
        if (!y.multiply(y).mod(P).equals(right)) throw new IllegalArgumentException("not a point on the curve");
        return new BigInteger[] {x, y};
    }

    /** Adds two points (null is the point at infinity). */
    private static BigInteger[] add(BigInteger[] p, BigInteger[] q) {
        if (p == null) return q;
        if (q == null) return p;
        BigInteger slope;
        if (p[0].equals(q[0])) {
            if (p[1].add(q[1]).mod(P).signum() == 0) return null;
            slope = p[0].multiply(p[0]).multiply(BigInteger.valueOf(3)).add(A).multiply(p[1].shiftLeft(1).modInverse(P)).mod(P);
        } else {
            slope = q[1].subtract(p[1]).multiply(q[0].subtract(p[0]).mod(P).modInverse(P)).mod(P);
        }
        BigInteger x = slope.multiply(slope).subtract(p[0]).subtract(q[0]).mod(P);
        BigInteger y = slope.multiply(p[0].subtract(x)).subtract(p[1]).mod(P);
        return new BigInteger[] {x, y};
    }

    /**
     * Multiplies a point by a number, in the same steps whatever the number
     * (one addition and one doubling per bit of a 257-bit number): how long it
     * takes says nothing about the code.
     */
    private static BigInteger[] mul(BigInteger[] p, BigInteger k) {
        // k plus the order, once or twice, is always 257 bits long and gives
        // the same point.
        BigInteger s = k.add(ORDER);
        if (s.bitLength() <= 256) s = s.add(ORDER);
        BigInteger[] r0 = p;
        BigInteger[] r1 = add(p, p);
        for (int i = s.bitLength() - 2; i >= 0; i--) {
            if (s.testBit(i)) {
                r0 = add(r0, r1);
                r1 = add(r1, r1);
            } else {
                r1 = add(r0, r1);
                r0 = add(r0, r0);
            }
        }
        return r0;
    }
}
