package com.chuanwen.jiayuektv;

/**
 * 手机话筒 P2P 语音包协议（局域网 UDP 直连，不经服务器中转）：
 *
 *   字节 0..3   魔数 'Y' 'Y' 'W' 'V'
 *   字节 4..5   micId (uint16 LE)：一次话筒会话的唯一编号，重开话筒换编号，旧缓冲自动作废
 *   字节 6..7   flags (uint16 LE)：bit0=开始(FLAG_START) bit1=结束(FLAG_STOP)
 *   字节 8..11  seq (uint32 LE)：帧序号，从 1 递增，用于丢弃乱序旧包
 *   字节 12..   PCM16 小端单声道 32kHz，每帧 20ms = 640 样本 = 1280 字节
 *
 * 一个数据包 1292 字节，小于以太网/Wi-Fi MTU 1500，不会 IP 分片。
 */
public final class VoiceProtocol {
    private VoiceProtocol() {}

    public static final int SAMPLE_RATE = 32000;
    public static final int FRAME_MS = 20;
    public static final int SAMPLES_PER_FRAME = 640;
    public static final int PCM_BYTES = SAMPLES_PER_FRAME * 2; // 1280
    public static final int HEADER_BYTES = 12;
    public static final int PACKET_BYTES = HEADER_BYTES + PCM_BYTES;
    public static final int DEFAULT_PORT = 19090;

    public static final int FLAG_START = 1;
    public static final int FLAG_STOP = 2;

    private static final byte M0 = 'Y', M1 = 'Y', M2 = 'W', M3 = 'V';

    /** 构造数据包；pcm 为 null 时只构造 12 字节控制包。 */
    public static byte[] makePacket(int micId, int flags, int seq, byte[] pcm, int pcmLen) {
        int body = pcm == null ? 0 : pcmLen;
        byte[] b = new byte[HEADER_BYTES + body];
        b[0] = M0; b[1] = M1; b[2] = M2; b[3] = M3;
        putU16(b, 4, micId);
        putU16(b, 6, flags);
        putU32(b, 8, seq);
        if (body > 0) System.arraycopy(pcm, 0, b, HEADER_BYTES, body);
        return b;
    }

    public static boolean isMagic(byte[] b, int len) {
        return len >= HEADER_BYTES && b[0] == M0 && b[1] == M1 && b[2] == M2 && b[3] == M3;
    }

    public static int u16(byte[] b, int off) { return getU16(b, off); }
    public static int getU16(byte[] b, int off) {
        return (b[off] & 0xFF) | ((b[off + 1] & 0xFF) << 8);
    }
    public static long u32(byte[] b, int off) { return getU32(b, off); }
    public static long getU32(byte[] b, int off) {
        return (b[off] & 0xFFL) | ((b[off + 1] & 0xFFL) << 8)
                | ((b[off + 2] & 0xFFL) << 16) | ((b[off + 3] & 0xFFL) << 24);
    }

    private static void putU16(byte[] b, int off, int v) {
        b[off] = (byte) (v & 0xFF);
        b[off + 1] = (byte) ((v >> 8) & 0xFF);
    }

    private static void putU32(byte[] b, int off, long v) {
        b[off] = (byte) (v & 0xFF);
        b[off + 1] = (byte) ((v >> 8) & 0xFF);
        b[off + 2] = (byte) ((v >> 16) & 0xFF);
        b[off + 3] = (byte) ((v >> 24) & 0xFF);
    }
}
