package com.palmdesk.core;

import java.math.BigInteger;

/**
 * Checks the phone's SPAKE2 (android/core/.../Spake2.java) against the PC's
 * (internal/pake): the same fixed numbers as pake.TestVector must give the
 * same message and confirmations. Run from the project folder:
 *
 *   javac -d build/spake2check android/core/src/main/java/com/palmdesk/core/Spake2.java tools/testing/spake2check/com/palmdesk/core/Spake2Check.java
 *   java -cp build/spake2check com.palmdesk.core.Spake2Check
 */
public final class Spake2Check {
    static String hex(byte[] b) {
        StringBuilder s = new StringBuilder();
        for (byte v : b) s.append(String.format("%02x", v));
        return s.toString();
    }

    static byte[] unhex(String s) {
        byte[] b = new byte[s.length() / 2];
        for (int i = 0; i < b.length; i++) b[i] = (byte) Integer.parseInt(s.substring(2 * i, 2 * i + 2), 16);
        return b;
    }

    public static void main(String[] args) throws Exception {
        Spake2 phone = new Spake2("123456789", new BigInteger("1f2e3d4c5b6a79880123456789abcdef0fedcba9876543211122334455667788", 16));
        byte[] pc = unhex("04a10df7238be55d15dc3a1b697e85c01bba53bcf1d08db85fb31efd76c6ce4bd67204450fc7b6ffc8a5c61728cd496711dda27f82b1c08b8925e372e4b2ca514a");
        Spake2.Keys k = phone.finish(pc, "context".getBytes("UTF-8"));
        String msg = hex(phone.message()), a = hex(k.phoneConfirm), b = hex(k.pcConfirm);
        System.out.println("phone message " + msg);
        System.out.println("phone confirms " + a);
        System.out.println("pc confirms " + b);
        boolean ok = msg.equals("044f21ab3c746ab5e745c761f5b5b3a35fa87859b11af336c0b148c83957034591d89da4e2b0a4ab1f0489dfef85ad24fb8eb78634ead65cbf5d93de2c6a6713a7")
            && a.equals("5b6e41ee4b831d1c38b2b998e6a7110abd07a6c512f5a46dc8759be9ad5168f5")
            && b.equals("3358663ad093719760a733ab40fcc80ffb7567248c31d0858feec834a48459c3");
        long t0 = System.nanoTime();
        Spake2 r = new Spake2("555000111");
        boolean point = r.message().length == 65 && r.message()[0] == 4;
        r.finish(pc, "context".getBytes("UTF-8"));
        System.out.println("one whole exchange on this machine: " + (System.nanoTime() - t0) / 1000000 + " ms");
        boolean refused = false;
        try {
            phone.finish(new byte[65], "context".getBytes("UTF-8"));
        } catch (IllegalArgumentException e) {
            refused = true;
        }
        System.out.println(ok && point && refused ? "the phone's implementation matches the PC's" : "MISMATCH");
        if (!(ok && point && refused)) System.exit(1);
    }
}
