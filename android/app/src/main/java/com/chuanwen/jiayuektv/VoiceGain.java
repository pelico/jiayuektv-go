package com.chuanwen.jiayuektv;

import java.util.Locale;

/**
 * 话筒数字增益与软限幅工具（纯 Java，无 Android 依赖，便于 JVM 单元测试）：
 *  - 收音端（手机麦克风）：通话音源原始电平偏低，发送前可按需放大；
 *  - 播放端（电视喇叭）：接收混音后放大送入 AudioTrack，高增益时用软限幅防止硬削波刺耳破音。
 */
final class VoiceGain {
    private VoiceGain() {}

    static final int[] SINK_STEPS = {-12, -9, -6, -3, 0, 3, 6, 9, 12, 15, 18, 21, 24};
    static final int[] SRC_STEPS = {-6, -3, 0, 3, 6, 9, 12, 15, 18, 21, 24};
    static final int DEFAULT_SINK_DB = 6;
    static final int DEFAULT_SRC_DB = 0;

    /** 在档位数组中找离 curDb 最近的档位并步进 deltaSteps，超界钳制到首尾。 */
    static int stepDb(int[] steps, int curDb, int deltaSteps) {
        int idx = 0;
        int bestDiff = Integer.MAX_VALUE;
        for (int i = 0; i < steps.length; i++) {
            int d = Math.abs(steps[i] - curDb);
            if (d < bestDiff) {
                bestDiff = d;
                idx = i;
            }
        }
        int next = idx + deltaSteps;
        if (next < 0) next = 0;
        if (next >= steps.length) next = steps.length - 1;
        return steps[next];
    }

    static float dbToLinear(int db) {
        int clamped = Math.max(-60, Math.min(30, db));
        return (float) Math.pow(10.0, clamped / 20.0);
    }

    static String formatDb(int db) {
        return (db > 0 ? "+" : "") + db + "dB（" + String.format(Locale.US, "%.1fx", dbToLinear(db)) + "）";
    }

    /**
     * 软限幅：-2.5dBFS（约 24000）以下为纯线性放大不染色；超过后按 tanh 平滑逼近 32767，
     * 避免高增益下直接截断成方波带来的爆音与啸叫谐波。
     */
    static int softLimit(float x) {
        final float knee = 24000f;
        float ax = x < 0 ? -x : x;
        if (ax <= knee) {
            return x >= 0 ? (int) (x + 0.5f) : -(int) (-x + 0.5f);
        }
        float range = 32767f - knee;
        float out = knee + (float) Math.tanh((ax - knee) / range) * range;
        int v = (int) (out + 0.5f);
        if (v > 32767) v = 32767;
        return x < 0 ? -v : v;
    }

    /** 对 16-bit PCM 小端字节数组原地应用增益并软限幅（gain==1 时跳过）。 */
    static void applyPcm16(byte[] buf, int len, float gainLin) {
        if (gainLin == 1.0f) return;
        int n = Math.min(len, buf.length) / 2;
        for (int i = 0; i < n; i++) {
            int s = (short) ((buf[i * 2] & 0xFF) | (buf[i * 2 + 1] << 8));
            int v = softLimit(s * gainLin);
            buf[i * 2] = (byte) (v & 0xFF);
            buf[i * 2 + 1] = (byte) ((v >> 8) & 0xFF);
        }
    }
}
