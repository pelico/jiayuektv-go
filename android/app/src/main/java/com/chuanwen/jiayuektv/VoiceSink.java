package com.chuanwen.jiayuektv;

import android.media.AudioFormat;
import android.media.AudioManager;
import android.media.AudioTrack;
import android.os.Handler;
import android.os.Looper;
import android.util.Log;

import org.json.JSONObject;

import java.io.IOException;
import java.net.DatagramPacket;
import java.net.DatagramSocket;
import java.net.InetSocketAddress;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * 电视端（接收端）P2P 话筒接收器：
 *  - 在局域网 UDP 端口（默认 19090，占用时顺延）直接接收手机发来的 20ms PCM 帧；
 *  - 每个 micId 维护独立抖动缓冲（起播预缓冲 3 帧=60ms，队列超过 12 帧=240ms 丢弃旧帧，
 *    保证网络抖动后延迟自动回落而不积压）；
 *  - 混音线程以 AudioTrack 阻塞写入为时钟源，把多路话筒 PCM 相加限幅后送入电视扬声器，
 *    与播放器伴奏由系统 AudioFlinger 自然混音，不占用服务端 CPU；
 *  - 每 4 秒向服务器 POST 一次心跳（端口 + 当前歌曲 id/进度/音轨），只作地址与进度信令。
 */
public class VoiceSink {
    private static final String TAG = "VoiceSink";
    private static final int PREBUFFER_FRAMES = 3;     // 60ms 抖动缓冲
    private static final int MAX_QUEUE_FRAMES = 12;    // 队列上限 240ms
    private static final long IDLE_TIMEOUT_MS = 1500;  // 无数据判定该路话筒已离线

    public interface Listener {
        long songId();
        long positionMs();
        int track();
        void onMicCount(int activeMics); // 主线程回调
    }

    private static class MicStream {
        final List<byte[]> queue = new ArrayList<>();
        long lastSeq = -1;
        long lastPacketAt = 0;
        boolean started = false;
        int emptyTicks = 0;
    }

    private final Listener listener;
    private final Map<Integer, MicStream> mics = new LinkedHashMap<>();
    private final Handler ui = new Handler(Looper.getMainLooper());
    private volatile boolean running = false;
    private volatile float gain = VoiceGain.dbToLinear(VoiceGain.DEFAULT_SINK_DB);
    private DatagramSocket socket;
    private Thread rxThread, mixThread, hbThread;
    private AudioTrack track;
    private int port = VoiceProtocol.DEFAULT_PORT;
    private int lastReportedCount = -1;

    public VoiceSink(Listener l) {
        this.listener = l;
    }

    public int getPort() { return port; }
    public boolean isRunning() { return running; }

    public void setGain(float g) { gain = Math.max(0f, Math.min(16f, g)); }
    /** 设置电视端话筒播放增益（dB），配合软限幅防爆音。 */
    public void setGainDb(int db) { gain = VoiceGain.dbToLinear(db); }

    public synchronized boolean start() {
        if (running) return true;
        int chosen = -1;
        DatagramSocket ds = null;
        for (int p = VoiceProtocol.DEFAULT_PORT; p < VoiceProtocol.DEFAULT_PORT + 10; p++) {
            try {
                ds = new DatagramSocket(p);
                ds.setReceiveBufferSize(256 * 1024);
                ds.setSoTimeout(1000);
                chosen = p;
                break;
            } catch (Exception ignored) {
            }
        }
        if (ds == null) {
            Log.w(TAG, "无法绑定 UDP 语音端口");
            return false;
        }
        socket = ds;
        port = chosen;
        running = true;
        mics.clear();

        rxThread = new Thread(this::rxLoop, "voice-rx");
        rxThread.start();
        mixThread = new Thread(this::mixLoop, "voice-mix");
        mixThread.start();
        hbThread = new Thread(this::hbLoop, "voice-hb");
        hbThread.start();
        Log.i(TAG, "P2P 话筒接收器已监听 UDP " + port);
        return true;
    }

    public synchronized void stop() {
        running = false;
        DatagramSocket ds = socket;
        socket = null;
        if (ds != null) ds.close();
        if (rxThread != null) rxThread.interrupt();
        if (mixThread != null) mixThread.interrupt();
        if (hbThread != null) hbThread.interrupt();
        releaseTrack();
        // 通知服务器注销本机接收器（异步，不阻塞销毁）
        new Thread(() -> {
            try {
                JSONObject o = new JSONObject();
                o.put("port", 0);
                Api.post("/api/voice/sink", o);
            } catch (Exception ignored) {
            }
        }).start();
    }

    private void rxLoop() {
        byte[] buf = new byte[2048];
        DatagramPacket pkt = new DatagramPacket(buf, buf.length);
        while (running) {
            try {
                pkt.setData(buf, 0, buf.length);
                socket.receive(pkt);
                int len = pkt.getLength();
                if (!VoiceProtocol.isMagic(buf, len)) continue;
                int micId = VoiceProtocol.getU16(buf, 4);
                int flags = VoiceProtocol.getU16(buf, 6);
                long seq = VoiceProtocol.getU32(buf, 8);
                long now = System.currentTimeMillis();
                synchronized (mics) {
                    MicStream m = mics.get(micId);
                    if ((flags & VoiceProtocol.FLAG_START) != 0 || m == null) {
                        if (m == null) m = new MicStream();
                        m.queue.clear();
                        m.started = false;
                        m.lastSeq = seq - 1;
                        mics.put(micId, m);
                    }
                    m.lastPacketAt = now;
                    if (len > VoiceProtocol.HEADER_BYTES) {
                        // 简单乱序丢弃：只接受更新的序号（局域网 UDP 基本有序）
                        if (seq > m.lastSeq) {
                            m.lastSeq = seq;
                            int plen = len - VoiceProtocol.HEADER_BYTES;
                            byte[] pcm = new byte[plen];
                            System.arraycopy(buf, VoiceProtocol.HEADER_BYTES, pcm, 0, plen);
                            m.queue.add(pcm);
                            while (m.queue.size() > MAX_QUEUE_FRAMES) {
                                m.queue.remove(0); // 积压即丢旧，防延迟越滚越大
                            }
                        }
                    }
                }
            } catch (java.net.SocketTimeoutException e) {
                // 每秒醒来检查 running
            } catch (IOException e) {
                if (!running) return;
            } catch (Exception e) {
                Log.w(TAG, "rx error: " + e.getMessage());
            }
        }
    }

    private void mixLoop() {
        byte[] out = new byte[VoiceProtocol.PCM_BYTES];
        int[] mix = new int[VoiceProtocol.SAMPLES_PER_FRAME];
        boolean playing = false;
        long lastActiveAt = 0;
        while (running) {
            int activeCount = 0;
            boolean hasFrame = false;
            synchronized (mics) {
                long now = System.currentTimeMillis();
                List<Integer> dead = null;
                for (Map.Entry<Integer, MicStream> e : mics.entrySet()) {
                    MicStream m = e.getValue();
                    if (now - m.lastPacketAt > IDLE_TIMEOUT_MS && m.queue.isEmpty()) {
                        if (dead == null) dead = new ArrayList<>();
                        dead.add(e.getKey());
                        continue;
                    }
                }
                if (dead != null) for (Integer k : dead) mics.remove(k);

                java.util.Arrays.fill(mix, 0);
                float g = gain;
                for (MicStream m : mics.values()) {
                    if (!m.started && m.queue.size() >= PREBUFFER_FRAMES) {
                        m.started = true;
                        m.emptyTicks = 0;
                    }
                    if (m.started) {
                        byte[] pcm = m.queue.isEmpty() ? null : m.queue.remove(0);
                        if (pcm != null) {
                            hasFrame = true;
                            m.emptyTicks = 0;
                            int n = Math.min(pcm.length, VoiceProtocol.PCM_BYTES) / 2;
                            for (int i = 0; i < n; i++) {
                                int v = (short) ((pcm[i * 2] & 0xFF) | (pcm[i * 2 + 1] << 8));
                                mix[i] += (int) (v * g);
                            }
                        } else {
                            // 欠载：少量插静音维持 AudioTrack 时钟，连续欠载回预缓冲态
                            m.emptyTicks++;
                            if (m.emptyTicks > 5) m.started = false;
                        }
                    }
                    if (m.started || !m.queue.isEmpty()) activeCount++;
                }
            }

            if (activeCount != lastReportedCount) {
                lastReportedCount = activeCount;
                final int c = activeCount;
                ui.post(() -> {
                    if (listener != null) listener.onMicCount(c);
                });
            }

            try {
                if (hasFrame || (playing && activeCount > 0)) {
                    if (track == null) {
                        int minBuf = AudioTrack.getMinBufferSize(
                                VoiceProtocol.SAMPLE_RATE,
                                AudioFormat.CHANNEL_OUT_MONO, AudioFormat.ENCODING_PCM_16BIT);
                        int bufBytes = Math.max(minBuf, VoiceProtocol.PCM_BYTES * 6); // ~120ms 输出缓冲
                        track = new AudioTrack(AudioManager.STREAM_MUSIC, VoiceProtocol.SAMPLE_RATE,
                                AudioFormat.CHANNEL_OUT_MONO, AudioFormat.ENCODING_PCM_16BIT,
                                bufBytes, AudioTrack.MODE_STREAM);
                        track.setStereoVolume(1.0f, 1.0f); // API 21 兼容（setVolume 在部分老固件不可用）
                    }
                    if (!playing) {
                        track.flush();
                        track.play();
                        playing = true;
                    }
                    for (int i = 0; i < VoiceProtocol.SAMPLES_PER_FRAME; i++) {
                        int v = VoiceGain.softLimit(mix[i]);
                        out[i * 2] = (byte) (v & 0xFF);
                        out[i * 2 + 1] = (byte) ((v >> 8) & 0xFF);
                    }
                    // 阻塞写入：以声卡消费速度作为循环节拍，无需 sleep
                    track.write(out, 0, out.length);
                    lastActiveAt = System.currentTimeMillis();
                } else {
                    if (playing) {
                        track.pause();
                        track.flush();
                        playing = false;
                    }
                    Thread.sleep(20);
                }
            } catch (InterruptedException e) {
                if (!running) break;
            } catch (Exception e) {
                Log.w(TAG, "mix error: " + e.getMessage());
                releaseTrack();
                playing = false;
                try { Thread.sleep(100); } catch (InterruptedException ignored) {}
            }
        }
        if (track != null) {
            try { track.pause(); track.flush(); } catch (Exception ignored) {}
        }
        releaseTrack();
    }

    private synchronized void releaseTrack() {
        if (track != null) {
            try { track.stop(); } catch (Exception ignored) {}
            try { track.release(); } catch (Exception ignored) {}
            track = null;
        }
    }

    private void hbLoop() {
        while (running) {
            try {
                if (Api.base != null && !Api.base.isEmpty() && listener != null) {
                    JSONObject o = new JSONObject();
                    o.put("port", port);
                    try { o.put("song_id", listener.songId()); } catch (Exception e) { o.put("song_id", 0); }
                    try { o.put("track", listener.track()); } catch (Exception e) { o.put("track", 0); }
                    try { o.put("position_ms", listener.positionMs()); } catch (Exception e) {
                        Log.w(TAG, "读取播放进度失败，本次按 0 上报", e);
                        o.put("position_ms", 0);
                    }
                    Api.HttpResult r = Api.post("/api/voice/sink", o);
                    if (r.code >= 400) Log.w(TAG, "话筒心跳失败 HTTP " + r.code + ": " + r.body);
                }
            } catch (Exception e) {
                Log.w(TAG, "话筒心跳异常: " + e);
            }
            try { Thread.sleep(4000); } catch (InterruptedException ignored) { return; }
        }
    }
}
