package com.chuanwen.jiayuektv;

import android.media.AudioFormat;
import android.media.AudioRecord;
import android.media.MediaRecorder;
import android.os.Handler;
import android.os.Looper;
import android.util.Log;

import org.json.JSONObject;

import java.io.File;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.RandomAccessFile;
import java.net.DatagramPacket;
import java.net.DatagramSocket;
import java.net.InetSocketAddress;
import java.util.Random;
import java.util.concurrent.TimeUnit;

import okhttp3.MediaType;
import okhttp3.MultipartBody;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.RequestBody;
import okhttp3.Response;

/**
 * 手机端（话筒端）：
 *  - AudioRecord 32kHz 单声道采集（优先 VOICE_COMMUNICATION 源以启用系统回声消除 AEC），
 *    按 20ms（1280 字节）分帧；开启话筒时通过 UDP 直发电视 VoiceSink，服务器不经手音频。
 *  - 可同时把采集到的人声写入本地 WAV 文件；停止后上传服务端与伴奏混音生成作品。
 */
public class VoiceMic {
    private static final String TAG = "VoiceMic";
    private static final long MAX_RECORD_BYTES = (long) VoiceProtocol.SAMPLE_RATE * 2 * 600; // 最长 10 分钟

    public interface Callback {
        void onState(boolean liveOn, boolean recording); // 主线程
        void onToast(String msg);                        // 主线程
        void onUploaded(boolean ok, String message, String playUrl); // 主线程
    }

    private final Callback cb;
    private final Handler ui = new Handler(Looper.getMainLooper());
    private final File cacheDir;
    private final OkHttpClient http;

    private volatile boolean running = false;
    private volatile boolean liveOn = false;
    private volatile boolean pttOn = false;
    private volatile boolean recording = false;
    private volatile InetSocketAddress target;
    private volatile int compMs = 120;
    private volatile float srcGain = 1.0f; // 收音增益线性倍率（默认 0dB=1.0x）

    private int micSessionId;
    private AudioRecord recorder;
    private Thread thread;
    private DatagramSocket udp;
    private DatagramPacket reusablePkt;

    // 录音状态（capture 线程内写文件，外部通过 start/stop 标志触发）
    private final Object fileLock = new Object();
    private FileOutputStream wavOut;
    private File wavFile;
    private long wavDataBytes = 0;
    private volatile long recStartPosMs = 0;
    private volatile long recSongId = -1;
    private volatile int recTrack = 1;
    private volatile String recNickname = "我";
    private volatile boolean pendingCloseUpload = false;

    public VoiceMic(android.content.Context ctx, Callback cb) {
        this.cacheDir = ctx.getCacheDir();
        this.cb = cb;
        this.micSessionId = 1000 + new Random().nextInt(50000);
        this.http = new OkHttpClient.Builder()
                .connectTimeout(10, TimeUnit.SECONDS)
                .readTimeout(120, TimeUnit.SECONDS)
                .writeTimeout(60, TimeUnit.SECONDS)
                .build();
    }

    public boolean isLiveOn() { return liveOn; }
    public boolean isRecording() { return recording; }
    public boolean isPttOn() { return pttOn; }
    public void setTarget(InetSocketAddress addr) { this.target = addr; }
    public InetSocketAddress getTarget() { return this.target; }
    public void setCompMs(int ms) { this.compMs = Math.max(-2000, Math.min(2000, ms)); }
    public int getCompMs() { return compMs; }
    /** 设置本机麦克风收音增益（dB），实时话筒与录音作品同时生效。 */
    public void setGainDb(int db) { this.srcGain = VoiceGain.dbToLinear(db); }

    public synchronized void start() {
        if (running) return;
        running = true;
        thread = new Thread(this::captureLoop, "voice-capture");
        thread.start();
    }

    /** 开启/关闭持续实时话筒。 */
    public void setLive(boolean on) {
        if (on && !liveOn) nextSession();
        liveOn = on;
        notifyState();
    }

    /** 按住说话按下/松开。 */
    public void setPtt(boolean on) {
        if (on && !pttOn && !liveOn) nextSession();
        pttOn = on;
        notifyState();
    }

    public boolean effectiveLive() { return liveOn || pttOn; }

    private synchronized void nextSession() {
        micSessionId = (micSessionId + 1) % 60000 + 1;
        seqCounter = 0;
        needFlagStart = true;
    }

    private int seqCounter = 0;
    private boolean needFlagStart = false;

    /** 开始录音并指定伴奏参考位置（来自服务器 sink 外推的电视播放进度）。 */
    public boolean startRecording(long songId, long songPosMs, int track, String nickname) {
        if (recording) return true;
        synchronized (fileLock) {
            if (recording) return true;
            try {
                recSongId = songId;
                recStartPosMs = Math.max(0, songPosMs);
                recTrack = track;
                recNickname = (nickname == null || nickname.trim().isEmpty()) ? "我" : nickname.trim();
                wavFile = new File(cacheDir, "voice_rec_" + System.currentTimeMillis() + ".wav");
                wavOut = new FileOutputStream(wavFile);
                writeWavHeader(wavOut, 0); // 占位头，结束时回填长度
                wavDataBytes = 0;
                recording = true;
                notifyState();
                return true;
            } catch (Exception e) {
                Log.w(TAG, "startRecording failed", e);
                closeQuietly();
                return false;
            }
        }
    }

    /** 停止录音；upload=true 时后台上传服务端混音，false 丢弃本次录音。 */
    public void stopRecording(boolean upload) {
        synchronized (fileLock) {
            if (!recording) return;
            recording = false;
            if (!upload) {
                closeQuietly();
                if (wavFile != null) wavFile.delete();
                wavFile = null;
            } else {
                // 由采集线程在写完最后一帧后统一封口 WAV 头并上传，避免并发读写同一文件
                pendingCloseUpload = true;
            }
        }
        notifyState();
    }

    private void captureLoop() {
        try {
            int minBuf = AudioRecord.getMinBufferSize(
                    VoiceProtocol.SAMPLE_RATE, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT);
            int bufBytes = Math.max(minBuf, VoiceProtocol.PCM_BYTES * 4);
            AudioRecord rec = buildRecorder(bufBytes);
            recorder = rec;
            if (rec == null || rec.getState() != AudioRecord.STATE_INITIALIZED) {
                toast("麦克风初始化失败，请检查权限");
                running = false;
                return;
            }
            rec.startRecording();

            udp = new DatagramSocket();
            udp.setTrafficClass(0x10); // IPTOS_LOWDELAY 低延迟优先
            reusablePkt = new DatagramPacket(new byte[VoiceProtocol.PACKET_BYTES], VoiceProtocol.PACKET_BYTES);
            byte[] frame = new byte[VoiceProtocol.PCM_BYTES];
            byte[] gainFrame = new byte[VoiceProtocol.PCM_BYTES];
            boolean wasStreaming = false;

            while (running) {
                int off = 0;
                while (off < frame.length && running) {
                    int n = rec.read(frame, off, frame.length - off);
                    if (n < 0) throw new IOException("AudioRecord read error " + n);
                    off += n;
                }
                if (!running) break;

                // 收音增益（软限幅）：0dB 时零拷贝直通原缓冲
                byte[] pcmOut = frame;
                float sg = srcGain;
                if (sg != 1.0f) {
                    System.arraycopy(frame, 0, gainFrame, 0, frame.length);
                    VoiceGain.applyPcm16(gainFrame, gainFrame.length, sg);
                    pcmOut = gainFrame;
                }

                // 1) 实时话筒：UDP 直发电视
                boolean streamNow = liveOn || pttOn;
                InetSocketAddress dst = target;
                if (streamNow && dst != null) {
                    if (!wasStreaming) {
                        needFlagStart = true;
                        seqCounter = 0;
                    }
                    wasStreaming = true;
                    seqCounter++;
                    int flags = needFlagStart ? VoiceProtocol.FLAG_START : 0;
                    needFlagStart = false;
                    byte[] pktBytes = VoiceProtocol.makePacket(micSessionId, flags, seqCounter, pcmOut, pcmOut.length);
                    reusablePkt.setData(pktBytes, 0, pktBytes.length);
                    reusablePkt.setSocketAddress(dst);
                    udp.send(reusablePkt);
                } else if (wasStreaming) {
                    // 刚松开话筒：发一个空负载 FLAG_STOP 让电视端立即清空余量（控制包 12 字节）
                    wasStreaming = false;
                    seqCounter++;
                    if (dst != null && dst.getAddress() != null) {
                        byte[] stop = VoiceProtocol.makePacket(micSessionId, VoiceProtocol.FLAG_STOP, seqCounter, null, 0);
                        DatagramPacket dp = new DatagramPacket(stop, stop.length, dst.getAddress(), dst.getPort());
                        udp.send(dp);
                    }
                }

                // 2) 本地录音写盘
                synchronized (fileLock) {
                    if (recording && wavOut != null) {
                        try {
                            wavOut.write(pcmOut, 0, pcmOut.length);
                            wavDataBytes += frame.length;
                        } catch (IOException e) {
                            Log.w(TAG, "wav write error: " + e.getMessage());
                        }
                        if (wavDataBytes >= MAX_RECORD_BYTES) {
                            recording = false;
                            pendingCloseUpload = true;
                        }
                    }
                }

                // 3) 处理停止录音后的封装上传（在后台线程执行，含回填 WAV 头）
                if (pendingCloseUpload) {
                    pendingCloseUpload = false;
                    finishAndUploadWav(false);
                }
            }
        } catch (Exception e) {
            if (running) {
                Log.w(TAG, "captureLoop error: " + e.getMessage());
                toast("话筒异常：" + e.getMessage());
            }
        } finally {
            running = false;
            liveOn = false;
            pttOn = false;
            synchronized (fileLock) {
                closeQuietly();
                if (wavFile != null) { wavFile.delete(); wavFile = null; }
            }
            releaseResources();
            notifyState();
        }
    }

    private AudioRecord buildRecorder(int bufBytes) {
        try {
            AudioRecord r = new AudioRecord(MediaRecorder.AudioSource.VOICE_COMMUNICATION,
                    VoiceProtocol.SAMPLE_RATE, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT, bufBytes);
            if (r.getState() == AudioRecord.STATE_INITIALIZED) return r;
            r.release();
        } catch (Exception e) {
            Log.w(TAG, "VOICE_COMMUNICATION unavailable, fallback MIC: " + e.getMessage());
        }
        return new AudioRecord(MediaRecorder.AudioSource.MIC,
                VoiceProtocol.SAMPLE_RATE, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT, bufBytes);
    }

    private void finishAndUploadWav(boolean abort) {
        File f;
        long dataBytes;
        synchronized (fileLock) {
            closeQuietly();
            f = wavFile;
            wavFile = null;
            dataBytes = wavDataBytes;
        }
        if (f == null) return;
        if (abort || dataBytes < 32000) { // 小于 0.5s 视为误触不上传
            f.delete();
            toast(abort ? "录音已取消" : "录音太短（<0.5s），未上传");
            return;
        }
        try {
            patchWavHeader(f);
        } catch (Exception e) {
            f.delete();
            toast("录音文件写入失败");
            return;
        }
        float durSec = dataBytes / (VoiceProtocol.SAMPLE_RATE * 2.0f);
        toast("录音完成（" + (int) durSec + "s），正在与伴奏混音…");
        long songId = recSongId, pos = recStartPosMs;
        int track = recTrack, comp = compMs;
        String nick = recNickname;
        new Thread(() -> {
            boolean ok = false;
            String msg = "";
            String url = "";
            try {
                RequestBody audioBody = RequestBody.create(MediaType.parse("audio/wav"), f);
                MultipartBody body = new MultipartBody.Builder()
                        .setType(MultipartBody.FORM)
                        .addFormDataPart("song_id", String.valueOf(songId))
                        .addFormDataPart("start_ms", String.valueOf(pos))
                        .addFormDataPart("comp_ms", String.valueOf(comp))
                        .addFormDataPart("track", String.valueOf(track))
                        .addFormDataPart("nickname", nick)
                        .addFormDataPart("audio", f.getName(), audioBody)
                        .build();
                Request req = new Request.Builder().url(Api.base + "/api/works").post(body).build();
                try (Response resp = http.newCall(req).execute()) {
                    String txt = resp.body() != null ? resp.body().string() : "";
                    if (resp.isSuccessful()) {
                        JSONObject j = new JSONObject(txt);
                        if (j.optBoolean("ok", false)) {
                            ok = true;
                            url = j.optString("url", "");
                            msg = "作品已生成，可在 /m/ 点歌页「作品」收听";
                        } else {
                            msg = "混音失败：" + txt;
                        }
                    } else {
                        msg = "上传失败(" + resp.code() + ")：" + txt;
                    }
                }
            } catch (Exception e) {
                msg = "作品上传异常：" + e.getMessage();
            } finally {
                f.delete();
            }
            final boolean fok = ok;
            final String fmsg = msg, furl = url;
            ui.post(() -> {
                if (cb != null) cb.onUploaded(fok, fmsg, furl);
                toast(fmsg);
            });
        }).start();
    }

    private void closeQuietly() {
        if (wavOut != null) {
            try { wavOut.close(); } catch (Exception ignored) {}
            wavOut = null;
        }
    }

    private void releaseResources() {
        try { if (udp != null) udp.close(); } catch (Exception ignored) {}
        udp = null;
        if (recorder != null) {
            try { recorder.stop(); } catch (Exception ignored) {}
            try { recorder.release(); } catch (Exception ignored) {}
            recorder = null;
        }
    }

    public synchronized void stop() {
        running = false;
        liveOn = false;
        pttOn = false;
        pendingCloseUpload = false;
        synchronized (fileLock) {
            recording = false;
            closeQuietly();
            if (wavFile != null) { wavFile.delete(); wavFile = null; }
        }
        releaseResources();
        if (thread != null) thread.interrupt();
        notifyState();
    }

    private void notifyState() {
        final boolean l = effectiveLive(), r = recording;
        ui.post(() -> { if (cb != null) cb.onState(l, r); });
    }

    private void toast(String s) {
        ui.post(() -> { if (cb != null) cb.onToast(s); });
    }

    private static void writeWavHeader(FileOutputStream out, int dataBytes) throws IOException {
        byte[] h = wavHeaderBytes(dataBytes);
        out.write(h, 0, h.length);
    }

    private static void patchWavHeader(File f) throws IOException {
        long len = f.length() - 44;
        try (RandomAccessFile raf = new RandomAccessFile(f, "rw")) {
            raf.seek(0);
            raf.write(wavHeaderBytes((int) len));
        }
    }

    private static byte[] wavHeaderBytes(int dataBytes) {
        byte[] h = new byte[44];
        h[0]='R'; h[1]='I'; h[2]='F'; h[3]='F';
        int riff = 36 + dataBytes;
        h[4]=(byte)(riff&0xFF); h[5]=(byte)((riff>>8)&0xFF); h[6]=(byte)((riff>>16)&0xFF); h[7]=(byte)((riff>>24)&0xFF);
        h[8]='W'; h[9]='A'; h[10]='V'; h[11]='E';
        h[12]='f'; h[13]='m'; h[14]='t'; h[15]=' ';
        h[16]=16; h[17]=0; h[18]=0; h[19]=0;
        h[20]=1; h[21]=0; // PCM
        h[22]=1; h[23]=0; // mono
        int sr = VoiceProtocol.SAMPLE_RATE;
        h[24]=(byte)(sr&0xFF); h[25]=(byte)((sr>>8)&0xFF); h[26]=(byte)((sr>>16)&0xFF); h[27]=(byte)((sr>>24)&0xFF);
        int br = sr * 2;
        h[28]=(byte)(br&0xFF); h[29]=(byte)((br>>8)&0xFF); h[30]=(byte)((br>>16)&0xFF); h[31]=(byte)((br>>24)&0xFF);
        h[32]=2; h[33]=0; h[34]=16; h[35]=0;
        h[36]='d'; h[37]='a'; h[38]='t'; h[39]='a';
        h[40]=(byte)(dataBytes&0xFF); h[41]=(byte)((dataBytes>>8)&0xFF);
        h[42]=(byte)((dataBytes>>16)&0xFF); h[43]=(byte)((dataBytes>>24)&0xFF);
        return h;
    }
}
