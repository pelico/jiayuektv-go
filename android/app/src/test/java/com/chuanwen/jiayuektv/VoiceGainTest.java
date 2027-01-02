package com.chuanwen.jiayuektv;

import org.junit.Test;

import static org.junit.Assert.*;

public class VoiceGainTest {
    @Test
    public void defaultGainMatchesExpectedMultiplier() {
        assertEquals(1.9953f, VoiceGain.dbToLinear(VoiceGain.DEFAULT_SINK_DB), 0.001f); // +6dB 约为 2.0x
        assertEquals(1.0f, VoiceGain.dbToLinear(VoiceGain.DEFAULT_SRC_DB), 0.001f);
        assertEquals(3.9811f, VoiceGain.dbToLinear(12), 0.001f); // +12dB 约为 4.0x
    }

    @Test
    public void stepDbClampsAtBoundsAndStepsBy3dB() {
        assertEquals(9, VoiceGain.stepDb(VoiceGain.SINK_STEPS, 6, 1));
        assertEquals(3, VoiceGain.stepDb(VoiceGain.SINK_STEPS, 6, -1));
        assertEquals(24, VoiceGain.stepDb(VoiceGain.SINK_STEPS, 21, 1));
        assertEquals(24, VoiceGain.stepDb(VoiceGain.SINK_STEPS, 24, 1));
        assertEquals(-12, VoiceGain.stepDb(VoiceGain.SINK_STEPS, -9, -1));
        assertEquals(-12, VoiceGain.stepDb(VoiceGain.SINK_STEPS, -12, -1));
        assertEquals(-6, VoiceGain.stepDb(VoiceGain.SRC_STEPS, -3, -1));
    }

    @Test
    public void softLimitIsLinearBelowKneeAndNeverClipsAboveMax() {
        assertEquals(0, VoiceGain.softLimit(0));
        assertEquals(10000, VoiceGain.softLimit(10000));
        assertEquals(-10000, VoiceGain.softLimit(-10000));
        assertEquals(24000, VoiceGain.softLimit(24000));

        int prev = 24000;
        for (float x = 24001; x < 200000; x *= 1.1f) {
            int v = VoiceGain.softLimit(x);
            int vn = VoiceGain.softLimit(-x);
            assertTrue(v >= prev);           // 单调不减，无翻转
            assertTrue(v <= 32767);          // 不越界
            assertEquals(-v, vn);            // 正负对称
            prev = v;
        }
        assertEquals(32767, VoiceGain.softLimit(100000f)); // 大信号平滑逼近并收敛于满幅，不越界
    }

    @Test
    public void applyPcm16BoostsQuietSignalAndPreservesEndian() {
        // 模拟通话音源常见小信号：幅度 2000，放大 +12dB(约 4 倍) 后应接近 8000，且不削顶
        byte[] pcm = new byte[4];
        short orig = 2000;
        pcm[0] = (byte) (orig & 0xFF);
        pcm[1] = (byte) (orig >> 8);
        short neg = -2000;
        pcm[2] = (byte) (neg & 0xFF);
        pcm[3] = (byte) (neg >> 8);

        VoiceGain.applyPcm16(pcm, pcm.length, VoiceGain.dbToLinear(12));
        int v0 = (short) ((pcm[0] & 0xFF) | (pcm[1] << 8));
        int v1 = (short) ((pcm[2] & 0xFF) | (pcm[3] << 8));
        assertTrue(v0 > 7800 && v0 < 8200);
        assertEquals(-v0, v1);

        // 满幅信号加 24dB 也不会超过 16bit 上限
        byte[] loud = new byte[]{(byte) 0xFF, (byte) 0x7F, (byte) 0x00, (byte) 0x80};
        VoiceGain.applyPcm16(loud, loud.length, VoiceGain.dbToLinear(24));
        int l0 = (short) ((loud[0] & 0xFF) | (loud[1] << 8));
        int l1 = (short) ((loud[2] & 0xFF) | (loud[3] << 8));
        assertTrue(l0 > 24000 && l0 <= 32767);
        assertTrue(l1 >= -32768 && l1 < -24000);
    }
}
