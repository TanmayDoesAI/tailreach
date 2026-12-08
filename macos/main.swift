// tailreach-capture — the native half of tailreach on macOS.
//
//   tailreach-capture                   streams the screen as low-latency H.264 while a viewer is
//                                       attached, injects input, shows the "screen shared" panel
//   tailreach-capture --settings SOCK   the settings window (see settings.swift)
//   tailreach-capture --menubar SOCK    the menu-bar item, started by tailreach (see menubar.swift)
//
// `tailreach` keeps one warm for a short while after a viewer leaves, so coming back is instant.
//   stdout: frames  [u32 big-endian length][u8 type][payload]
//             type 1 = decoder config: [u16 json length][json {codec,w,h}][avcC or hvcC]
//             type 2 = video:          [u8 keyframe][u64 timestamp µs][length-prefixed NAL units]
//             type 3 = event (json):   {"t":"started"|"error"|"cursor"|"displays",...}
//             type 4 = audio:          [u64 timestamp µs][one 20 ms Opus packet] (only if the viewer asked)
//             type 5 = frame info, just before its video message: [u64 LTR token, 0 = none][u8 flags]
//                      flags: 1 = the encoder wants this frame acknowledged (LTR), 2 = an LTR
//                      refresh (a P-frame that repairs a loss), 4 = no other frame refers to it;
//                      with still tiles, the changed cells follow (see "tiles" below)
//             type 6 = a lossless still tile (only with "tiles"; see below)
//   stdin:   one JSON command per line (see `handle(_:)`)
//             {"t":"scale","f":0.75} captures at that fraction of the size "start" asked for,
//             without restarting capture. Only tailreach's rate control sends it (a low
//             bitrate reads better with fewer pixels); viewers can't. "start" carries the
//             current one as "scale".
//             {"t":"hold","ms":600} encodes nothing for that long (0 ends it): the path is
//             backed up. Also only from tailreach's rate control.
//             With "ltr" in "start" (long-term references): {"t":"ltrack","tok":N} says the
//             viewer has frame N; {"t":"ltrfix"} repairs a loss with a P-frame that refers to
//             an acknowledged frame (a keyframe if none is). "layers" in "start": temporal
//             layers, every other frame one that nothing refers to.
//             With "tiles" in "start" (lossless still tiles): capture is BGRA, each type 5
//             also carries [u32 capture number][u8 cols][u8 rows][bits of the cells changed],
//             and cells that stay still are sent as type 6 = [u32 capture number][u16 cell]
//             [u16 x, y, w, h][u16 frame w, h][PNG], within {"t":"tilecredit","bytes":N} (renewed 4x a
//             second). {"t":"tilereset"} sends them all again; {"t":"tiles","on":false} stops.
//             All three come from tailreach only.
//             "only" and "second" in "start" (tailreach only): a device's second screen, its
//             own helper. Capture only that display (no falling back to another one), and
//             show this helper's panel below the first one.
import AppKit
import ApplicationServices
import AVFoundation
import Carbon
import SwiftUI
import CoreMedia
import Foundation
import ImageIO
import IOKit
import ScreenCaptureKit
import VideoToolbox

signal(SIGPIPE, SIG_IGN)

// MARK: - Output

let outLock = NSLock()

func emit(_ type: UInt8, _ payload: Data) {
    var frame = Data(capacity: payload.count + 5)
    let n = UInt32(payload.count).bigEndian
    withUnsafeBytes(of: n) { frame.append(contentsOf: $0) }
    frame.append(type)
    frame.append(payload)
    outLock.lock()
    defer { outLock.unlock() }
    frame.withUnsafeBytes { raw in
        var off = 0
        while off < raw.count {
            let w = write(1, raw.baseAddress! + off, raw.count - off)
            if w <= 0 {
                if errno == EINTR { continue }
                exit(0) // parent went away
            }
            off += w
        }
    }
}

func event(_ obj: [String: Any]) {
    // NaN or infinity (a display that just went away) would raise an ObjC exception that
    // `try?` can't catch, and the helper would die without ending its capture session.
    guard JSONSerialization.isValidJSONObject(obj),
          let d = try? JSONSerialization.data(withJSONObject: obj) else { return }
    emit(3, d)
}

func log(_ s: String) {
    FileHandle.standardError.write("[capture] \(s)\n".data(using: .utf8)!)
}

/// Debug logging, compiled in only by `make DEBUG=1` (-D DEBUG_LOG). The message is an
/// autoclosure, so a normal build never even builds the string.
@inline(__always) func dlog(_ msg: @autoclosure () -> String) {
    #if DEBUG_LOG
    FileHandle.standardError.write("\(dlogTime.string(from: Date())) · [capture] \(msg())\n".data(using: .utf8)!)
    #endif
}
#if DEBUG_LOG
private let dlogTime: DateFormatter = { let f = DateFormatter(); f.dateFormat = "HH:mm:ss"; return f }()
#endif

/// Debug builds: how long frames wait in capture and in the encoder, summarised every 2 s.
#if DEBUG_LOG
final class Lag {
    private var cap: [Double] = [], enc: [Double] = [], at = Date()
    private var dropped = 0
    private let lock = NSLock()
    func add(capture: Double? = nil, encode: Double? = nil, drop: Bool = false) {
        lock.lock(); defer { lock.unlock() }
        if drop { dropped += 1 }
        if let capture { cap.append(capture * 1000) }
        if let encode { enc.append(encode * 1000) }
        guard Date().timeIntervalSince(at) > 2 else { return }
        func p(_ a: [Double], _ f: Double) -> Int { a.isEmpty ? -1 : Int(a.sorted()[min(a.count - 1, Int(f * Double(a.count)))]) }
        dlog("lag ms: capture p50 \(p(cap, 0.5)) p95 \(p(cap, 0.95)) · encode p50 \(p(enc, 0.5)) p95 \(p(enc, 0.95)) · \(cap.count / 2) fps · \(dropped) dropped by the encoder")
        cap = []; enc = []; dropped = 0; at = Date()
    }
}
let lag = Lag()
#endif

// MARK: - Encoder (VideoToolbox, hardware H.264 or HEVC, low-latency rate control)

final class Encoder {
    private var session: VTCompressionSession?
    private var lastConfig: Data?
    private var boosted = false
    private var width = 0, height = 0
    var forceKey = true
    var bitrate = 8_000_000
    var fps = 60
    var hevc = false // HEVC: sharper text at the same bitrate, for viewers that can decode it
    var ltr = false  // long-term references: a loss is repaired with a small P-frame, not a keyframe
    var layers = false // temporal layers: every other frame is one nothing refers to, so losing it costs nothing
    var tiles = false  // BGRA input (still tiles on): say the colour conversion outright
    var refreshNext = false            // the next frame repairs a loss (ltrfix)
    // Still tiles: the changed-cell bits of frames handed to the encoder and not out yet.
    // Each frame repeats them, so a frame the encoder drops loses no change (see note).
    private let noteLock = NSLock()
    private var unsent: [UInt8] = []
    private var acked: [NSNumber] = [] // LTR tokens the viewer has, for the next frame

    func setup(width: Int, height: Int) {
        invalidate()
        self.width = width
        self.height = height
        let spec = [kVTVideoEncoderSpecification_EnableLowLatencyRateControl: kCFBooleanTrue] as CFDictionary
        var s: VTCompressionSession?
        let st = VTCompressionSessionCreate(
            allocator: nil, width: Int32(width), height: Int32(height),
            codecType: hevc ? kCMVideoCodecType_HEVC : kCMVideoCodecType_H264, encoderSpecification: spec,
            imageBufferAttributes: nil, compressedDataAllocator: nil,
            outputCallback: nil, refcon: nil, compressionSessionOut: &s)
        guard st == noErr, let s else {
            event(["t": "error", "msg": "encoder create failed (\(st))"])
            return
        }
        // (No PrioritizeEncodingSpeedOverQuality: the low-latency encoder refuses it, -12900.)
        set(s, kVTCompressionPropertyKey_RealTime, kCFBooleanTrue)
        set(s, kVTCompressionPropertyKey_AllowFrameReordering, kCFBooleanFalse)
        set(s, kVTCompressionPropertyKey_ProfileLevel,
            hevc ? kVTProfileLevel_HEVC_Main_AutoLevel : kVTProfileLevel_H264_ConstrainedHigh_AutoLevel)
        set(s, kVTCompressionPropertyKey_ExpectedFrameRate, fps as CFNumber)
        set(s, kVTCompressionPropertyKey_MaxKeyFrameIntervalDuration, 30 as CFNumber)
        if ltr { set(s, kVTCompressionPropertyKey_EnableLTR, kCFBooleanTrue) }
        if layers { set(s, kVTCompressionPropertyKey_BaseLayerFrameRateFraction, 0.5 as CFNumber) }
        if tiles { // RGB in, so the encoder converts: to what every browser assumes
            set(s, kVTCompressionPropertyKey_ColorPrimaries, kCVImageBufferColorPrimaries_ITU_R_709_2)
            set(s, kVTCompressionPropertyKey_TransferFunction, kCVImageBufferTransferFunction_ITU_R_709_2)
            set(s, kVTCompressionPropertyKey_YCbCrMatrix, kCVImageBufferYCbCrMatrix_ITU_R_709_2)
        }
        VTCompressionSessionPrepareToEncodeFrames(s)
        session = s
        lastConfig = nil
        forceKey = true
        boosted = false
        refreshNext = false
        acked = []
        noteLock.lock(); unsent = []; noteLock.unlock()
        setBitrate(bitrate)
    }

    /// The viewer has the frame with this LTR token: the encoder may refer to it from now on.
    func ack(_ token: Int) {
        if ltr, acked.count < 64 { acked.append(token as NSNumber) }
    }

    private var refused = Set<String>()

    /// Sets one encoder property and says so, once, if the encoder refuses it: a refused
    /// property is otherwise silent, and a setting that does nothing looks like one that works.
    private func set(_ s: VTCompressionSession, _ key: CFString, _ value: CFTypeRef) {
        let st = VTSessionSetProperty(s, key: key, value: value)
        if st != noErr, refused.insert(key as String).inserted {
            log("encoder refused \(key) (\(st))")
        }
    }

    /// The next keyframe carries the decoder config again (for a viewer that just reconnected).
    func resendConfig() {
        lastConfig = nil
        forceKey = true
    }

    func setBitrate(_ bps: Int) {
        bitrate = max(500_000, min(bps, 50_000_000))
        dlog("encoder bitrate \(bitrate / 1000) kbps")
        guard let s = session else { return }
        boosted = false
        set(s, kVTCompressionPropertyKey_AverageBitRate, bitrate as CFNumber)
    }

    /// More bits for the few frames that sharpen a still screen: the link is idle then, and
    /// at the normal rate each of them only gets a moving frame's share.
    func boost(_ on: Bool) {
        guard on != boosted, let s = session else { return }
        boosted = on
        let bps = on ? min(bitrate * 5 / 2, 50_000_000) : bitrate
        set(s, kVTCompressionPropertyKey_AverageBitRate, bps as CFNumber)
    }

    /// note: with still tiles, [u32 capture number][u8 cols][u8 rows][bits of the cells
    /// changed since the last frame] (Tiles.takeNote); it goes out in this frame's type 5.
    func encode(_ pb: CVPixelBuffer, pts: CMTime, note: Data? = nil) {
        // The capture changed size (scale): a new session at the new size, which starts
        // with a keyframe and sends its new decoder config first.
        let w = CVPixelBufferGetWidth(pb), h = CVPixelBufferGetHeight(pb)
        if w != width || h != height {
            dlog("encoder: frames are now \(w)x\(h), was \(width)x\(height)")
            setup(width: w, height: h)
        }
        guard let s = session else { return }
        var opts: [CFString: Any] = [:]
        var refresh = false
        if forceKey {
            opts[kVTEncodeFrameOptionKey_ForceKeyFrame] = kCFBooleanTrue
            forceKey = false
            refreshNext = false
        } else if refreshNext {
            opts[kVTEncodeFrameOptionKey_ForceLTRRefresh] = kCFBooleanTrue
            refreshNext = false
            refresh = true
        }
        if !acked.isEmpty {
            opts[kVTEncodeFrameOptionKey_AcknowledgedLTRTokens] = acked as CFArray
            acked = []
        }
        let props: CFDictionary? = opts.isEmpty ? nil : opts as CFDictionary
        let note = merge(note)
        #if DEBUG_LOG
        let t0 = CACurrentMediaTime()
        #endif
        VTCompressionSessionEncodeFrame(s, imageBuffer: pb, presentationTimeStamp: pts, duration: .invalid,
                                        frameProperties: props, infoFlagsOut: nil) { [weak self] status, _, sb in
            guard status == noErr, let sb else {
                #if DEBUG_LOG
                lag.add(drop: true) // the rate control skipped it (no sample buffer)
                #endif
                self?.dropped(note)
                return
            }
            #if DEBUG_LOG
            lag.add(encode: CACurrentMediaTime() - t0)
            #endif
            self?.output(sb, refresh: refresh, note: note)
        }
    }

    /// This frame's note, plus the cells of frames still in the encoder (or dropped by it):
    /// whichever of them comes out first tells the viewer. Kept until a frame carrying them is out.
    private func merge(_ note: Data?) -> Data? {
        guard var note, note.count > 6 else { return note }
        noteLock.lock()
        defer { noteLock.unlock() }
        if unsent.count == note.count - 6 {
            for i in unsent.indices { note[6 + i] |= unsent[i] }
        }
        unsent = [UInt8](note[6...])
        return note
    }

    /// A frame is out: its cells are with the viewer, unless a later frame changed them again
    /// (that frame carries them itself, and a drop puts them back).
    private func delivered(_ note: Data?) {
        guard let note, note.count > 6 else { return }
        noteLock.lock()
        defer { noteLock.unlock() }
        if unsent.count == note.count - 6 {
            for i in unsent.indices { unsent[i] &= ~note[6 + i] }
        }
    }

    private func dropped(_ note: Data?) {
        guard let note, note.count > 6 else { return }
        noteLock.lock()
        defer { noteLock.unlock() }
        if unsent.count == note.count - 6 {
            for i in unsent.indices { unsent[i] |= note[6 + i] }
        }
    }

    private func output(_ sb: CMSampleBuffer, refresh: Bool, note: Data?) {
        guard let block = sb.dataBuffer else { return }
        let attachments = CMSampleBufferGetSampleAttachmentsArray(sb, createIfNecessary: false) as? [[CFString: Any]]
        let isKey = !((attachments?.first?[kCMSampleAttachmentKey_NotSync] as? Bool) ?? false)

        if isKey, let fd = sb.formatDescription,
           let atoms = CMFormatDescriptionGetExtension(fd, extensionKey: kCMFormatDescriptionExtension_SampleDescriptionExtensionAtoms) as? [String: Any],
           let cfg = (atoms["avcC"] ?? atoms["hvcC"]) as? Data, cfg.count >= 13, cfg != lastConfig {
            lastConfig = cfg
            let dims = CMVideoFormatDescriptionGetDimensions(fd)
            // WebCodecs' name for the stream: profile and level from the config record.
            let codec = atoms["hvcC"] != nil
                ? String(format: "hvc1.%d.6.%@%d.B0", cfg[1] & 0x1f, cfg[1] & 0x20 != 0 ? "H" : "L", cfg[12])
                : String(format: "avc1.%02x%02x%02x", cfg[1], cfg[2], cfg[3])
            let json = try! JSONSerialization.data(withJSONObject: ["codec": codec, "w": dims.width, "h": dims.height])
            var p = Data()
            withUnsafeBytes(of: UInt16(json.count).bigEndian) { p.append(contentsOf: $0) }
            p.append(json)
            p.append(cfg)
            emit(1, p)
        }

        // What tailreach needs to know about this frame for loss recovery (type 5).
        let token = (attachments?.first?[kVTSampleAttachmentKey_RequireLTRAcknowledgementToken] as? NSNumber)?.uint64Value ?? 0
        let reference = (attachments?.first?[kCMSampleAttachmentKey_IsDependedOnByOthers] as? Bool) ?? true
        var info = Data(count: 9)
        withUnsafeBytes(of: token.bigEndian) { info.replaceSubrange(0..<8, with: $0) }
        info[8] = (ltr && token != 0 ? 1 : 0) | (refresh && !isKey ? 2 : 0) | (reference ? 0 : 4)
        if let note { info.append(note) }
        emit(5, info)
        delivered(note)

        let len = CMBlockBufferGetDataLength(block)
        var p = Data(count: 9 + len)
        p[0] = isKey ? 1 : 0
        let us = UInt64(max(0, CMSampleBufferGetPresentationTimeStamp(sb).seconds * 1_000_000)).bigEndian
        p.withUnsafeMutableBytes { raw in
            withUnsafeBytes(of: us) { raw.baseAddress!.advanced(by: 1).copyMemory(from: $0.baseAddress!, byteCount: 8) }
            _ = CMBlockBufferCopyDataBytes(block, atOffset: 0, dataLength: len, destination: raw.baseAddress!.advanced(by: 9))
        }
        emit(2, p)
    }

    func invalidate() {
        if let s = session {
            VTCompressionSessionCompleteFrames(s, untilPresentationTimeStamp: .invalid)
            VTCompressionSessionInvalidate(s)
        }
        session = nil
    }
}

// MARK: - Audio (the Mac's sound as Opus, only when the viewer turns it on)

/// Collects the captured sound into 20 ms blocks and encodes each as one Opus packet,
/// which is what WebRTC carries.
final class AudioEncoder {
    static let rate = 48_000.0
    static let block: AVAudioFrameCount = 960 // 20 ms
    private let pcm = AVAudioFormat(commonFormat: .pcmFormatFloat32, sampleRate: rate, channels: 2, interleaved: false)!
    private var opus: AVAudioFormat
    private let conv: AVAudioConverter?
    private let pending: AVAudioPCMBuffer
    private var pendingAt: UInt64 = 0 // µs of the first sample in `pending`

    init() {
        var asbd = AudioStreamBasicDescription(mSampleRate: AudioEncoder.rate, mFormatID: kAudioFormatOpus, mFormatFlags: 0,
                                               mBytesPerPacket: 0, mFramesPerPacket: UInt32(AudioEncoder.block), mBytesPerFrame: 0,
                                               mChannelsPerFrame: 2, mBitsPerChannel: 0, mReserved: 0)
        opus = AVAudioFormat(streamDescription: &asbd)!
        conv = AVAudioConverter(from: pcm, to: opus)
        conv?.bitRate = 96_000
        pending = AVAudioPCMBuffer(pcmFormat: pcm, frameCapacity: AudioEncoder.block)!
    }

    func add(_ sb: CMSampleBuffer) {
        guard let fd = sb.formatDescription, let asbd = CMAudioFormatDescriptionGetStreamBasicDescription(fd),
              let fmt = AVAudioFormat(streamDescription: asbd),
              fmt.commonFormat == .pcmFormatFloat32, !fmt.isInterleaved, fmt.sampleRate == AudioEncoder.rate else {
            dlog("audio: unexpected format \(String(describing: sb.formatDescription))")
            return
        }
        let n = AVAudioFrameCount(sb.numSamples)
        guard n > 0, let buf = AVAudioPCMBuffer(pcmFormat: fmt, frameCapacity: n) else { return }
        buf.frameLength = n // sizes the buffer list the copy fills
        let st = CMSampleBufferCopyPCMDataIntoAudioBufferList(sb, at: 0, frameCount: Int32(n), into: buf.mutableAudioBufferList)
        guard st == noErr, let src = buf.floatChannelData, let dst = pending.floatChannelData else {
            dlog("audio: copy failed (\(st)), \(fmt)")
            return
        }
        var at = UInt64(max(0, sb.presentationTimeStamp.seconds * 1_000_000))
        var off: AVAudioFrameCount = 0
        while off < n {
            if pending.frameLength == 0 { pendingAt = at }
            let take = min(n - off, AudioEncoder.block - pending.frameLength)
            for c in 0..<2 {
                let from = src[min(c, Int(fmt.channelCount) - 1)] + Int(off) // mono: the same in both ears
                (dst[c] + Int(pending.frameLength)).update(from: from, count: Int(take))
            }
            pending.frameLength += take
            off += take
            at += UInt64(Double(take) / AudioEncoder.rate * 1_000_000)
            if pending.frameLength == AudioEncoder.block {
                encode()
                pending.frameLength = 0
            }
        }
    }

    private func encode() {
        guard let conv else { return }
        let out = AVAudioCompressedBuffer(format: opus, packetCapacity: 1, maximumPacketSize: max(conv.maximumOutputPacketSize, 1500))
        var fed = false
        var err: NSError?
        _ = conv.convert(to: out, error: &err) { _, status in
            if fed { status.pointee = .noDataNow; return nil }
            fed = true
            status.pointee = .haveData
            return self.pending
        }
        guard err == nil, out.packetCount > 0, out.byteLength > 0 else {
            dlog("audio: encode gave nothing (\(String(describing: err)))")
            return
        }
        var p = Data(capacity: 8 + Int(out.byteLength))
        withUnsafeBytes(of: pendingAt.bigEndian) { p.append(contentsOf: $0) }
        p.append(Data(bytes: out.data, count: Int(out.byteLength)))
        emit(4, p)
    }
}

// MARK: - Still tiles (lossless text, opt-in: "tiles" in "start")

/// The screen as a grid of cells: which ones each captured frame changed (ScreenCaptureKit's
/// dirty rects), and which have stopped changing long enough to send again losslessly, as a
/// PNG of the captured pixels that the viewer draws over the video. Every frame carries the
/// cells changed since the one before (type 5), so the viewer drops a tile the moment newer
/// content reaches its cell. Used only on the capture queue, except `encQ`.
final class Tiles {
    static let still = 0.2   // s a cell stays unchanged before it's sent as a tile
    static let maxInFlight = 2
    var on = false           // the viewer draws tiles; without, the grid only sizes the damage
    var credit = 0           // tile bytes tailreach allows now (tilecredit), renewed 4 times a second
    private(set) var cell = 256
    private(set) var cols = 0, rows = 0
    private var w = 0, h = 0
    private var changedSeq: [UInt32] = [] // capture number of each cell's last change
    private var changedAt: [CFTimeInterval] = []
    private var sentSeq: [UInt32] = []    // ...of the change the tile sent covers (0: none sent)
    private var pending: [UInt8] = []     // cells changed since the last note (bit i: byte i/8, MSB first)
    private var inFlight = 0
    #if DEBUG_LOG
    private var hashes: [UInt64] = []     // each cell's pixels at the last check (dirty-rect audit)
    private var markedSince: [UInt8] = []
    private var checks = 0, missed = 0, checkedAt: CFTimeInterval = 0
    #endif
    private let encQ = DispatchQueue(label: "tiles", qos: .utility)

    var count: Int { cols * rows }

    /// Frames of this size from now on: a fresh grid (the viewer drops its tiles on a new size).
    func resize(w: Int, h: Int, seq: UInt32) {
        guard w != self.w || h != self.h else { return }
        self.w = w
        self.h = h
        // 256-pixel cells, bigger past 4096 pixels: a frame's note has at most 16x16 cells.
        cell = max(256, ((max(w, h) + 15) / 16 + 15) & ~15)
        cols = (w + cell - 1) / cell
        rows = (h + cell - 1) / cell
        changedSeq = Array(repeating: seq, count: count)
        changedAt = Array(repeating: 0, count: count)
        sentSeq = Array(repeating: 0, count: count)
        pending = Array(repeating: 0, count: (count + 7) / 8)
        #if DEBUG_LOG
        hashes = []
        markedSince = pending
        #endif
    }

    /// Send every tile again (a new viewer, or the viewer lost track of what it has).
    func reset() {
        sentSeq = Array(repeating: 0, count: count)
    }

    private func set(_ i: Int, seq: UInt32, now: CFTimeInterval) {
        changedSeq[i] = seq
        changedAt[i] = now
        pending[i >> 3] |= 0x80 >> UInt8(i & 7)
        #if DEBUG_LOG
        if !markedSince.isEmpty { markedSince[i >> 3] |= 0x80 >> UInt8(i & 7) }
        #endif
    }

    /// Marks the cells under these rects (frame pixels; nil: all of it) as changed by capture
    /// seq. Returns the share of the screen's cells that changed.
    func mark(_ rects: [CGRect]?, seq: UInt32, now: CFTimeInterval) -> Double {
        guard count > 0 else { return 0 }
        guard let rects else {
            for i in 0..<count { set(i, seq: seq, now: now) }
            return 1
        }
        var n = 0
        let bounds = CGRect(x: 0, y: 0, width: w, height: h)
        for r in rects {
            let r = r.intersection(bounds)
            if r.isNull || r.isEmpty { continue }
            let c0 = Int(r.minX) / cell, c1 = min(cols - 1, (Int(r.maxX.rounded(.up)) - 1) / cell)
            let r0 = Int(r.minY) / cell, r1 = min(rows - 1, (Int(r.maxY.rounded(.up)) - 1) / cell)
            guard c0 <= c1, r0 <= r1 else { continue }
            for row in r0...r1 {
                for col in c0...c1 {
                    let i = row * cols + col
                    if changedSeq[i] != seq { n += 1 }
                    set(i, seq: seq, now: now)
                }
            }
        }
        return Double(n) / Double(count)
    }

    /// The note for the frame about to be encoded: [u32 seq][u8 cols][u8 rows][bits], the
    /// cells changed since the last note. Nil while tiles are off.
    func takeNote(seq: UInt32) -> Data? {
        guard on, count > 0 else { return nil }
        var d = Data(capacity: 6 + pending.count)
        withUnsafeBytes(of: seq.bigEndian) { d.append(contentsOf: $0) }
        d.append(UInt8(cols))
        d.append(UInt8(rows))
        d.append(contentsOf: pending)
        for i in pending.indices { pending[i] = 0 }
        return d
    }

    /// Sends the cells that have been still a moment and aren't sent yet, newest change
    /// first, while the credit lasts. pb is the latest capture (number seq).
    func send(from pb: CVPixelBuffer, seq: UInt32, now: CFTimeInterval, done: @escaping (Int) -> Void) {
        guard on, credit > 0, inFlight < Tiles.maxInFlight, count > 0,
              CVPixelBufferGetPixelFormatType(pb) == kCVPixelFormatType_32BGRA,
              CVPixelBufferGetWidth(pb) == w, CVPixelBufferGetHeight(pb) == h else { return }
        let due = (0..<count).filter { sentSeq[$0] != changedSeq[$0] && now - changedAt[$0] >= Tiles.still }
            .sorted { changedAt[$0] > changedAt[$1] }
        for i in due.prefix(Tiles.maxInFlight - inFlight) {
            let x = i % cols * cell, y = i / cols * cell
            let tw = min(cell, w - x), th = min(cell, h - y)
            guard let px = Tiles.copy(pb, x: x, y: y, w: tw, h: th) else { return }
            sentSeq[i] = changedSeq[i]
            inFlight += 1
            let (fw, fh) = (w, h)
            encQ.async {
                var n = 0
                if let png = Tiles.png(px, w: tw, h: th) {
                    var m = Data(capacity: 18 + png.count)
                    withUnsafeBytes(of: seq.bigEndian) { m.append(contentsOf: $0) }
                    for v in [i, x, y, tw, th, fw, fh] { withUnsafeBytes(of: UInt16(v).bigEndian) { m.append(contentsOf: $0) } }
                    m.append(png)
                    emit(6, m)
                    n = m.count
                }
                done(n)
            }
        }
    }

    /// Called back on the capture queue once a tile is out (bytes sent, 0 if it failed).
    func sent(_ bytes: Int) {
        inFlight = max(0, inFlight - 1)
        credit -= bytes
    }

    private static func copy(_ pb: CVPixelBuffer, x: Int, y: Int, w: Int, h: Int) -> Data? {
        guard CVPixelBufferLockBaseAddress(pb, .readOnly) == kCVReturnSuccess else { return nil }
        defer { CVPixelBufferUnlockBaseAddress(pb, .readOnly) }
        guard let base = CVPixelBufferGetBaseAddress(pb) else { return nil }
        let stride = CVPixelBufferGetBytesPerRow(pb)
        var d = Data(count: w * h * 4)
        d.withUnsafeMutableBytes { out in
            for row in 0..<h {
                (out.baseAddress! + row * w * 4).copyMemory(from: base + (y + row) * stride + x * 4, byteCount: w * 4)
            }
        }
        return d
    }

    /// A lossless PNG of BGRA pixels (sRGB, as captured), without the 3 KB colour profile
    /// ImageIO embeds: browsers take an untagged PNG as sRGB anyway.
    private static func png(_ px: Data, w: Int, h: Int) -> Data? {
        guard let provider = CGDataProvider(data: px as CFData),
              let cs = CGColorSpace(name: CGColorSpace.sRGB),
              let img = CGImage(width: w, height: h, bitsPerComponent: 8, bitsPerPixel: 32, bytesPerRow: w * 4, space: cs,
                                bitmapInfo: CGBitmapInfo(rawValue: CGBitmapInfo.byteOrder32Little.rawValue | CGImageAlphaInfo.noneSkipFirst.rawValue),
                                provider: provider, decode: nil, shouldInterpolate: false, intent: .defaultIntent) else { return nil }
        let out = NSMutableData()
        guard let dst = CGImageDestinationCreateWithData(out, "public.png" as CFString, 1, nil) else { return nil }
        CGImageDestinationAddImage(dst, img, nil)
        guard CGImageDestinationFinalize(dst) else { return nil }
        return stripPNGChunk(out as Data, "iCCP")
    }

    #if DEBUG_LOG
    /// Debug builds: every 15th frame, check that every cell whose pixels changed was marked
    /// by a dirty rect since the last check. A miss would leave a stale tile on the viewer.
    func audit(_ pb: CVPixelBuffer, now: CFTimeInterval) {
        checks += 1
        guard on, checks % 15 == 0, CVPixelBufferGetPixelFormatType(pb) == kCVPixelFormatType_32BGRA,
              CVPixelBufferGetWidth(pb) == w, CVPixelBufferGetHeight(pb) == h,
              CVPixelBufferLockBaseAddress(pb, .readOnly) == kCVReturnSuccess else { return }
        defer { CVPixelBufferUnlockBaseAddress(pb, .readOnly) }
        guard let base = CVPixelBufferGetBaseAddress(pb) else { return }
        let stride = CVPixelBufferGetBytesPerRow(pb)
        var now_ = [UInt64](repeating: 0xcbf29ce484222325, count: count)
        for y in 0..<h {
            let row = (base + y * stride).assumingMemoryBound(to: UInt32.self)
            for col in 0..<cols {
                var hv = now_[y / cell * cols + col]
                for x in col * cell..<min(w, (col + 1) * cell) { hv = (hv ^ UInt64(row[x])) &* 0x100000001b3 }
                now_[y / cell * cols + col] = hv
            }
        }
        if hashes.count == count {
            for i in 0..<count where hashes[i] != now_[i] && markedSince[i >> 3] & (0x80 >> UInt8(i & 7)) == 0 { missed += 1 }
        }
        hashes = now_
        for i in markedSince.indices { markedSince[i] = 0 }
        if missed > 0, now - checkedAt > 1 {
            dlog("tiles: \(missed) changed cells had no dirty rect (stale tiles possible)")
            missed = 0
            checkedAt = now
        }
    }
    #endif
}

/// A PNG without its chunks of this type.
func stripPNGChunk(_ png: Data, _ type: String) -> Data {
    let b = [UInt8](png)
    guard b.count > 8 else { return png }
    var out = Data(b[0..<8])
    var i = 8
    while i + 12 <= b.count {
        let len = b[i..<i + 4].reduce(0) { $0 << 8 | Int($1) }
        let end = i + 12 + len
        guard end <= b.count else { return png }
        if String(bytes: b[i + 4..<i + 8], encoding: .ascii) != type { out.append(contentsOf: b[i..<end]) }
        i = end
    }
    return out
}

/// Text, or something moving? From how much of the screen each frame changes, with
/// hysteresis: three frames in a row changing over 30% of the cells is motion (video,
/// scrolling, a window drag); half a second under 10% is back to text (typing, a cursor).
/// Text sharpens soon after it stops changing; motion waits longer, to keep the bits for frames.
final class Damage {
    var on = true // off: the timing from before (debug builds compare the two, "nomodes")
    private(set) var motion = false
    private var big = 0
    private var smallSince: CFTimeInterval = 0

    func add(_ share: Double, now: CFTimeInterval) {
        big = share > 0.3 ? big + 1 : 0
        if share < 0.1 {
            if smallSince == 0 { smallSince = now }
        } else {
            smallSince = 0
        }
        if !motion, big >= 3 {
            motion = true
            dlog("damage: motion")
        } else if motion, smallSince > 0, now - smallSince > 0.5 {
            motion = false
            dlog("damage: text")
        }
    }

    /// Seconds still before the first sharpening re-encode, and how many there are.
    var refineAfter: Double { !on ? 0.2 : motion ? 0.3 : 0.15 }
    var refineCount: Int { !on || !motion ? 4 : 2 }
}

// MARK: - Capture (ScreenCaptureKit)

/// The most pixels a second the stream captures and encodes: a 2560x1664 screen at 60 fps,
/// which an M2's encoder keeps up with in low-latency mode (about 10 ms a frame). Bigger
/// asks (a 4K display, a large iPad) are scaled to fit; at 30 fps twice the pixels fit.
let maxPixelRate = 2560.0 * 1664 * 60

final class Capture: NSObject, SCStreamOutput, SCStreamDelegate {
    let q = DispatchQueue(label: "capture", qos: .userInteractive)
    let audioQ = DispatchQueue(label: "audio", qos: .userInteractive)
    let enc = Encoder()
    private var audio: AudioEncoder?
    private var stream: SCStream?
    private var lastPB: CVPixelBuffer?
    private var lastFrameAt = Date()
    private var refinements = 0
    private var timer: DispatchSourceTimer?
    private var params: [Int] = []
    private var startedEvent: [String: Any] = [:]
    private var wanted: (Int, Int, Int, Bool, CGDirectDisplayID, Bool, Bool, Bool, Bool, Bool)? // what the viewer asked for, for automatic retries
    private var streamCfg: SCStreamConfiguration?
    private var fullW = 0, fullH = 0 // the size the viewer asked for: scale never goes above it
    private var scale = 1.0
    private var retries = 0
    private var holdUntil: CFTimeInterval = 0 // no encoding before this (see hold)
    private var held = 0                      // frames not encoded because of a hold
    let tiles = Tiles()
    let damage = Damage()
    private var seq: UInt32 = 0               // captures so far (a tile names the one it's from)
    var onlyDisplay = false                   // a second screen: its own display or nothing, never another

    /// While the path is backed up (tailreach sees a deep queue), frames that would only
    /// queue behind it aren't encoded at all. Skipping a frame before the encoder costs
    /// nothing: the next one is coded against the last one sent, so no keyframe is needed
    /// after. It lasts ms and lapses unless renewed, so a hold can never outlive its reason.
    func hold(ms: Double) {
        q.async {
            self.holdUntil = ms > 0 ? CACurrentMediaTime() + min(ms, 2000) / 1000 : 0
            if ms <= 0, self.held > 0 {
                dlog("hold over: \(self.held) frames not encoded")
                self.held = 0
                self.encodeNowIfIdle()
            }
        }
    }
    private var holding: Bool { CACurrentMediaTime() < holdUntil }

    /// macOS's capture service sometimes drops a session (it's busy, or the Mac is hot).
    /// Start it again a few times, backing off, while someone is still watching.
    private func retryLater(_ why: String) {
        guard let w = wanted, retries < 5 else {
            event(["t": "error", "msg": why, "needsPermission": !CGPreflightScreenCaptureAccess()])
            return
        }
        retries += 1
        let delay = 0.3 * pow(2, Double(retries - 1))
        dlog("capture start failed (\(why)), retry \(retries) in \(delay) s")
        log("capture interrupted (\(why)); retry \(retries) in \(delay)s")
        DispatchQueue.main.asyncAfter(deadline: .now() + delay) {
            guard viewing else { return }
            Task { self.stream = nil; self.params = []; await self.start(maxW: w.0, maxH: w.1, fps: w.2, cursor: w.3, display: w.4, hevc: w.5, sound: w.6, ltr: w.7, layers: w.8, tiles: w.9, scale: self.scale) }
        }
    }

    /// display 0 means the main display. One that's gone (unplugged) falls back to it too.
    func start(maxW: Int, maxH: Int, fps: Int, cursor: Bool, display: CGDirectDisplayID, hevc: Bool, sound: Bool, ltr: Bool, layers: Bool, tiles wantTiles: Bool, scale: Double) async {
        // Same settings and still running (a viewer coming back): just send a fresh keyframe.
        wanted = (maxW, maxH, fps, cursor, display, hevc, sound, ltr, layers, wantTiles)
        self.scale = scale
        q.sync {
            holdUntil = 0 // a new viewer: whatever held the last one's path is gone
            tiles.on = wantTiles
            tiles.credit = 0
            tiles.reset() // ...and it has no tiles yet
        }
        let p = [maxW, maxH, fps, cursor ? 1 : 0, Int(display), hevc ? 1 : 0, sound ? 1 : 0, ltr ? 1 : 0, layers ? 1 : 0, wantTiles ? 1 : 0]
        if stream != nil, p == params {
            dlog("start: same settings, still capturing: fresh keyframe only")
            await applyScale()
            resendConfig()
            event(startedEvent)
            return
        }
        do {
            let content = try await SCShareableContent.excludingDesktopWindows(false, onScreenWindowsOnly: true)
            let fallback = onlyDisplay ? nil
                : content.displays.first(where: { $0.displayID == CGMainDisplayID() }) ?? content.displays.first
            guard let d = content.displays.first(where: { $0.displayID == display }) ?? fallback else {
                event(["t": "error", "msg": onlyDisplay ? "the second screen's display is gone" : "no display"])
                return
            }
            // Leave our own "screen shared" panel out of the stream.
            let filter: SCContentFilter
            if let me = content.applications.first(where: { $0.processID == getpid() }) {
                filter = SCContentFilter(display: d, excludingApplications: [me], exceptingWindows: [])
            } else {
                filter = SCContentFilter(display: d, excludingWindows: [])
            }
            let scale = Double(filter.pointPixelScale)
            let nativeW = Double(filter.contentRect.width) * scale
            let nativeH = Double(filter.contentRect.height) * scale
            var f = min(1.0, Double(maxW) / nativeW, Double(maxH) / nativeH)
            // No more pixels a second than the encoder keeps up with in low-latency mode:
            // past that it drops frames (4K at 60 fps loses about one in five on an M2).
            let px = nativeW * f * nativeH * f * Double(fps)
            if px > maxPixelRate {
                f *= (maxPixelRate / px).squareRoot()
                dlog("capture size capped at \(Int(nativeW * f))x\(Int(nativeH * f)) for \(fps) fps")
            }
            fullW = Int(nativeW * f) & ~1
            fullH = Int(nativeH * f) & ~1
            let (w, h) = scaled()

            let cfg = SCStreamConfiguration()
            cfg.width = w
            cfg.height = h
            cfg.minimumFrameInterval = CMTime(value: 1, timescale: CMTimeScale(fps))
            if wantTiles {
                // Still tiles need the screen's own pixels, full colour. The encoder converts.
                cfg.pixelFormat = kCVPixelFormatType_32BGRA
                cfg.colorSpaceName = CGColorSpace.sRGB
            } else {
                cfg.pixelFormat = kCVPixelFormatType_420YpCbCr8BiPlanarVideoRange // what the encoder wants: no conversion
                cfg.colorMatrix = CGDisplayStream.yCbCrMatrix_ITU_R_709_2
            }
            cfg.queueDepth = 5
            cfg.showsCursor = cursor // false when the viewer draws the cursor itself (feels instant)
            // Sound only when the viewer turned it on (off by default). Never this helper's own.
            cfg.capturesAudio = sound
            if sound {
                cfg.sampleRate = Int(AudioEncoder.rate)
                cfg.channelCount = 2
                cfg.excludesCurrentProcessAudio = true
            }

            if let old = stream { try? await old.stopCapture() }
            q.sync {
                enc.fps = fps
                enc.hevc = hevc
                enc.ltr = ltr
                enc.layers = layers
                enc.tiles = wantTiles
                enc.setup(width: w, height: h)
                lastPB = nil
            }
            let s = SCStream(filter: filter, configuration: cfg, delegate: self)
            try s.addStreamOutput(self, type: .screen, sampleHandlerQueue: q)
            audio = sound ? AudioEncoder() : nil
            if sound { try s.addStreamOutput(self, type: .audio, sampleHandlerQueue: audioQ) }
            try await s.startCapture()
            stream = s
            streamCfg = cfg
            params = p
            retries = 0
            shownDisplay = d.displayID // input and cursor reports follow the display being shown
            startRefineTimer()
            dlog("capturing display \(d.displayID) at \(w)x\(h) (native \(Int(nativeW))x\(Int(nativeH))), \(fps) fps, \(enc.bitrate / 1000) kbps")
            startedEvent = ["t": "started", "w": w, "h": h, "nativeW": Int(nativeW), "nativeH": Int(nativeH),
                            "ptW": Double(filter.contentRect.width), "ptH": Double(filter.contentRect.height),
                            "display": Int(d.displayID)]
            event(startedEvent)
        } catch {
            if !CGPreflightScreenCaptureAccess() {
                event(["t": "error", "msg": error.localizedDescription, "needsPermission": true])
            } else {
                retryLater(error.localizedDescription)
            }
        }
    }

    func stop() async {
        dlog("capture stopped")
        wanted = nil
        timer?.cancel()
        if let s = stream { try? await s.stopCapture() }
        stream = nil
        streamCfg = nil
        params = []
    }

    /// The capture size at the current scale: even, and never under 640 px on the long side.
    private func scaled() -> (Int, Int) {
        let f = max(min(1, scale), min(1, 640 / Double(max(fullW, fullH, 1))))
        return (Int(Double(fullW) * f) & ~1, Int(Double(fullH) * f) & ~1)
    }

    func setScale(_ f: Double) async {
        scale = f
        await applyScale()
    }

    /// Changes the capture size in place: no new capture session, so no gap and no
    /// "Screen Recording" flicker. Frames arrive at the new size and the encoder follows
    /// them (Encoder.encode).
    private func applyScale() async {
        guard let s = stream, let cfg = streamCfg else { return }
        let (w, h) = scaled()
        guard w != cfg.width || h != cfg.height else { return }
        let (oldW, oldH) = (cfg.width, cfg.height)
        dlog("capture scale \(Int(scale * 100))%: \(oldW)x\(oldH) → \(w)x\(h)")
        cfg.width = w
        cfg.height = h
        do {
            try await s.updateConfiguration(cfg)
        } catch {
            log("capture resize failed: \(error.localizedDescription)")
            cfg.width = oldW // still capturing at the old size
            cfg.height = oldH
        }
    }

    func stream(_ stream: SCStream, didOutputSampleBuffer sb: CMSampleBuffer, of type: SCStreamOutputType) {
        if type == .audio {
            if sb.isValid { audio?.add(sb) }
            return
        }
        guard type == .screen, sb.isValid,
              let info = (CMSampleBufferGetSampleAttachmentsArray(sb, createIfNecessary: false) as? [[SCStreamFrameInfo: Any]])?.first,
              let raw = info[.status] as? Int, SCFrameStatus(rawValue: raw) == .complete,
              let pb = sb.imageBuffer else { return }
        lastPB = pb
        lastFrameAt = Date()
        refinements = 0
        // Which cells this frame changed (frame pixels; none given: take it all as changed).
        seq &+= 1
        if seq == 0 { seq = 1 }
        let now = CACurrentMediaTime()
        tiles.resize(w: CVPixelBufferGetWidth(pb), h: CVPixelBufferGetHeight(pb), seq: seq)
        let rects = (info[.dirtyRects] as? [NSDictionary])?.compactMap { CGRect(dictionaryRepresentation: $0 as CFDictionary) }
        damage.add(tiles.mark(rects, seq: seq, now: now), now: now)
        #if DEBUG_LOG
        tiles.audit(pb, now: now)
        #endif
        if holding {
            held += 1 // its changed cells go with the next frame encoded
            return
        }
        #if DEBUG_LOG
        lag.add(capture: (CMClockGetTime(CMClockGetHostTimeClock()) - sb.presentationTimeStamp).seconds)
        #endif
        enc.boost(false)
        enc.encode(pb, pts: sb.presentationTimeStamp, note: tiles.takeNote(seq: seq))
    }

    func stream(_ stream: SCStream, didStopWithError error: Error) {
        // Stop Sharing in macOS's own menu: end the session, exactly like our panel's Stop.
        if (error as NSError).domain == SCStreamErrorDomain,
           (error as NSError).code == SCStreamError.userStopped.rawValue {
            wanted = nil
            event(["t": "stop-request"])
            return
        }
        retryLater(error.localizedDescription)
    }

    /// When the screen stops changing, re-encode the last frame a few times, with more bits
    /// each (boost), so text sharpens up.
    private func startRefineTimer() {
        timer?.cancel()
        let t = DispatchSource.makeTimerSource(queue: q)
        t.schedule(deadline: .now() + .milliseconds(100), repeating: .milliseconds(100))
        t.setEventHandler { [weak self] in
            guard let self, let pb = self.lastPB, !self.holding else { return }
            let idle = Date().timeIntervalSince(self.lastFrameAt)
            let still = idle > self.damage.refineAfter
            if (still && self.refinements < self.damage.refineCount) || self.enc.forceKey || self.enc.refreshNext {
                self.refinements += 1
                if still { self.enc.boost(true) }
                self.enc.encode(pb, pts: CMClockGetTime(CMClockGetHostTimeClock()), note: self.tiles.takeNote(seq: self.seq))
            }
            self.sendTiles()
        }
        t.resume()
        timer = t
    }

    /// Still tiles that are due, within the credit (on the capture queue).
    private func sendTiles() {
        guard let pb = lastPB else { return }
        tiles.send(from: pb, seq: seq, now: CACurrentMediaTime()) { [weak self] n in
            self?.q.async { self?.tiles.sent(n); self?.sendTiles() }
        }
    }
    func tileCredit(_ bytes: Int) { q.async { self.tiles.credit = max(0, bytes); self.sendTiles() } }
    func resendTiles() { q.async { self.tiles.reset() } }
    func stopTiles() { q.async { self.tiles.on = false } }

    func requestKeyframe() { dlog("keyframe requested"); q.async { self.enc.forceKey = true; self.encodeNowIfIdle() } }
    func ackLTR(_ token: Int) { q.async { self.enc.ack(token) } }
    /// A loss the viewer can't recover from by itself: with LTR, a small P-frame that refers
    /// to a frame it has (the encoder makes a keyframe if it has none acknowledged).
    func repairLoss() {
        dlog("LTR refresh requested")
        q.async {
            if self.enc.ltr { self.enc.refreshNext = true } else { self.enc.forceKey = true }
            self.encodeNowIfIdle()
        }
    }
    func resendConfig() { q.async { self.enc.resendConfig(); self.encodeNowIfIdle() } }

    /// A still screen produces no frames; answer a keyframe request right away from the
    /// last one instead of waiting for the refinement timer.
    private func encodeNowIfIdle() {
        guard let pb = lastPB, !holding, Date().timeIntervalSince(lastFrameAt) > 0.05 else { return }
        enc.encode(pb, pts: CMClockGetTime(CMClockGetHostTimeClock()), note: tiles.takeNote(seq: seq))
    }
    func setBitrate(_ bps: Int) { q.async { self.enc.setBitrate(bps) } }
}

// MARK: - Input (CGEvent)

final class Input {
    let src = CGEventSource(stateID: .hidSystemState)
    var down = [false, false, false]
    var held = Set<CGKeyCode>() // keys pressed but not yet released
    var layout: KeyLayout? // the Mac's current keyboard layout, set from the main thread

    var bounds: CGRect { CGDisplayBounds(shownDisplay) }
    var pos: CGPoint { CGEvent(source: nil)?.location ?? .zero }

    func clamp(_ p: CGPoint) -> CGPoint {
        let b = bounds
        guard b.width > 0, b.height > 0 else { return p }   // the shown display is gone
        return CGPoint(x: min(max(p.x, b.minX), b.maxX - 1), y: min(max(p.y, b.minY), b.maxY - 1))
    }

    func move(to p: CGPoint, mods: CGEventFlags) {
        // A second screen's pointer stays on its own display: none (it's gone) means no move.
        if capture.onlyDisplay, bounds.isEmpty { return }
        let p = clamp(p)
        let (type, btn): (CGEventType, CGMouseButton) =
            down[0] ? (.leftMouseDragged, .left) : down[1] ? (.rightMouseDragged, .right) : (.mouseMoved, .left)
        let e = CGEvent(mouseEventSource: src, mouseType: type, mouseCursorPosition: p, mouseButton: btn)
        e?.flags = mods
        e?.post(tap: .cghidEventTap)
    }

    func moveAbs(_ x: Double, _ y: Double, mods: CGEventFlags) {
        let b = bounds
        guard b.width > 0, b.height > 0, x.isFinite, y.isFinite else { return }
        move(to: CGPoint(x: b.minX + x * b.width, y: b.minY + y * b.height), mods: mods)
    }

    func moveRel(_ dx: Double, _ dy: Double, mods: CGEventFlags) {
        let p = pos
        move(to: CGPoint(x: p.x + dx, y: p.y + dy), mods: mods)
    }

    /// A second screen acts only where the pointer is on its own display: the pointer is the
    /// Mac's one, and whoever has the Mac may just have moved it to another screen.
    private var away: Bool { capture.onlyDisplay && !bounds.contains(pos) }

    func button(_ b: Int, down isDown: Bool, clicks: Int, mods: CGEventFlags) {
        guard (0...2).contains(b), !(isDown && away) else { return }
        let types: [(CGEventType, CGEventType)] = [(.leftMouseDown, .leftMouseUp), (.rightMouseDown, .rightMouseUp), (.otherMouseDown, .otherMouseUp)]
        let e = CGEvent(mouseEventSource: src, mouseType: isDown ? types[b].0 : types[b].1,
                        mouseCursorPosition: pos, mouseButton: CGMouseButton(rawValue: UInt32(b))!)
        e?.setIntegerValueField(.mouseEventClickState, value: Int64(max(1, clicks)))
        e?.flags = mods
        e?.post(tap: .cghidEventTap)
        down[b] = isDown
    }

    /// Lets go of any button or key still held (a viewer that left mid-drag or mid-press).
    func releaseAll() {
        for b in 0..<3 where down[b] { button(b, down: false, clicks: 1, mods: []) }
        for k in held { post(k, down: false, flags: []) }
        held.removeAll()
    }

    /// Scrolls like a real trackpad: continuous pixel deltas tagged with a gesture phase
    /// (began/changed/ended) or a momentum phase (begin/continue/end), so Mac apps glide,
    /// decelerate and rubber-band natively.
    func scroll(_ dx: Double, _ dy: Double, phase: String?, momentum: String?) {
        guard !away, let e = CGEvent(scrollWheelEvent2Source: src, units: .pixel, wheelCount: 2,
                              wheel1: Int32(dy.rounded()), wheel2: Int32(dx.rounded()), wheel3: 0) else { return }
        e.setIntegerValueField(.scrollWheelEventIsContinuous, value: 1)
        e.setDoubleValueField(.scrollWheelEventFixedPtDeltaAxis1, value: dy)
        e.setDoubleValueField(.scrollWheelEventFixedPtDeltaAxis2, value: dx)
        e.setIntegerValueField(.scrollWheelEventPointDeltaAxis1, value: Int64(dy.rounded()))
        e.setIntegerValueField(.scrollWheelEventPointDeltaAxis2, value: Int64(dx.rounded()))
        let phases: [String: Int64] = ["begin": 1, "change": 2, "end": 4, "cancel": 8]
        let momenta: [String: Int64] = ["begin": 1, "continue": 2, "end": 3]
        if let p = phase, let v = phases[p] { e.setIntegerValueField(.scrollWheelEventScrollPhase, value: v) }
        if let m = momentum, let v = momenta[m] { e.setIntegerValueField(.scrollWheelEventMomentumPhase, value: v) }
        e.post(tap: .cghidEventTap)
    }

    /// A key press, or with `down` just its press or its release (a key held on the viewer's
    /// keyboard: games, hold-to-repeat). `rep` marks the viewer's own key repeats.
    func key(_ name: String, mods: CGEventFlags, down: Bool? = nil, rep: Bool = false) {
        var flags = mods
        var code: CGKeyCode
        var text: [UInt16]?
        if held.contains(Input.fnKey) { flags.insert(.maskSecondaryFn) } // 🌐 held from the viewer
        if name == "capslock" {
            // A lock, not a held key: one toggle per press, so it can never be left stuck down.
            if down != false { toggleCapsLock() }
            return
        }
        if let c = Input.named[name] {
            code = c
            if Input.arrows.contains(name) { flags.formUnion([.maskNumericPad, .maskSecondaryFn]) }
            if Input.keypad.contains(c) { flags.insert(.maskNumericPad) }
        } else if name.count == 1, flags.isDisjoint(with: [.maskCommand, .maskControl, .maskAlternate]),
                  let (c, shift) = Input.keyFor(Character(name)) {
            code = c
            if shift { flags.insert(.maskShift) }
            // A plain character keeps its text, so another layout on the Mac still types it.
            text = Array(name.utf16)
        } else if name.count == 1, let (c, shift) = chordKey(Character(name), cmd: flags.contains(.maskCommand)) {
            // A shortcut has no text to carry, and macOS reads its key through the Mac's own
            // layout: press the key that makes this character there (⌘A on AZERTY isn't US "a").
            code = c
            if shift { flags.insert(.maskShift) }
        } else {
            if down != false { type(name) }
            return
        }
        for d in down.map({ [$0] }) ?? [true, false] { post(code, down: d, flags: flags, text: text, rep: rep) }
        if let down { if down { held.insert(code) } else { held.remove(code) } }
    }

    /// The key for a character in a shortcut: on the Mac's current layout if it has it
    /// (⌘ shortcuts read the layout's ⌘ level, as macOS does), else the US key.
    func chordKey(_ ch: Character, cmd: Bool) -> (CGKeyCode, Bool)? {
        if let l = layout, let k = (cmd ? l.cmd[ch] : nil) ?? l.plain[ch] {
            // Digits that need Shift (AZERTY): ⌘1 there is ⌘ and the unshifted number-row key.
            if k.1, ch.isASCII, ch.isNumber { return Input.keyFor(ch) }
            return k
        }
        return Input.keyFor(ch)
    }

    /// Posts one key event. Fn (🌐) is a modifier, so it goes as flagsChanged, the way the
    /// real key does; that's what lets a single press open the emoji picker or switch input.
    func post(_ code: CGKeyCode, down: Bool, flags: CGEventFlags, text: [UInt16]? = nil, rep: Bool = false) {
        guard let e = CGEvent(keyboardEventSource: src, virtualKey: code, keyDown: down) else { return }
        if code == Input.fnKey {
            e.type = .flagsChanged
            e.flags = down ? flags.union(.maskSecondaryFn) : flags.subtracting(.maskSecondaryFn)
        } else {
            e.flags = flags
        }
        if let text { e.keyboardSetUnicodeString(stringLength: text.count, unicodeString: text) }
        if rep { e.setIntegerValueField(.keyboardEventAutorepeat, value: 1) }
        e.post(tap: .cghidEventTap)
    }

    /// Flips Caps Lock. A posted Caps Lock key doesn't change the lock itself, so set it on
    /// the HID system (which then tells apps); only if that's unavailable, post flagsChanged.
    func toggleCapsLock() {
        let service = IOServiceGetMatchingService(kIOMainPortDefault, IOServiceMatching(kIOHIDSystemClass))
        defer { IOObjectRelease(service) }
        var connect: io_connect_t = 0
        if service != 0, IOServiceOpen(service, mach_task_self_, UInt32(kIOHIDParamConnectType), &connect) == KERN_SUCCESS {
            defer { IOServiceClose(connect) }
            var on = false
            if IOHIDGetModifierLockState(connect, Int32(kIOHIDCapsLockState), &on) == KERN_SUCCESS,
               IOHIDSetModifierLockState(connect, Int32(kIOHIDCapsLockState), !on) == KERN_SUCCESS { return }
        }
        let on = CGEventSource.flagsState(.hidSystemState).contains(.maskAlphaShift)
        guard let e = CGEvent(keyboardEventSource: src, virtualKey: 57, keyDown: !on) else { return }
        e.type = .flagsChanged
        e.flags = on ? [] : .maskAlphaShift
        e.post(tap: .cghidEventTap)
    }

    /// Types text. A character on a US key goes as that real key press (with Shift if it
    /// needs it), so web apps and games see the key itself: YouTube's Shift+> or Space, say.
    /// The character itself rides along, so another keyboard layout on the Mac still types it.
    func type(_ text: String) {
        for ch in text {
            if ch == "\n" || ch == "\r" { key("return", mods: []); continue }
            let u = Array(String(ch).utf16)
            let k = Input.keyFor(ch)
            for d in [true, false] {
                let e = CGEvent(keyboardEventSource: src, virtualKey: k?.0 ?? 0, keyDown: d)
                e?.flags = k?.1 == true ? .maskShift : []
                e?.keyboardSetUnicodeString(stringLength: u.count, unicodeString: u)
                e?.post(tap: .cghidEventTap)
            }
        }
    }

    // Media / brightness keys go through NSEvent "system defined" events.
    func media(_ name: String) {
        let keys: [String: Int] = ["volup": 0, "voldown": 1, "brup": 2, "brdown": 3, "mute": 7, "play": 16, "next": 17, "prev": 18]
        guard let k = keys[name] else { return }
        for d in [true, false] {
            let flags = NSEvent.ModifierFlags(rawValue: d ? 0xa00 : 0xb00)
            let ev = NSEvent.otherEvent(with: .systemDefined, location: .zero, modifierFlags: flags, timestamp: 0,
                                        windowNumber: 0, context: nil, subtype: 8,
                                        data1: (k << 16) | (d ? 0xa00 : 0xb00), data2: -1)
            ev?.cgEvent?.post(tap: .cghidEventTap)
        }
    }

    static func flags(_ mods: [String]) -> CGEventFlags {
        var f: CGEventFlags = []
        for m in mods {
            switch m {
            case "cmd": f.insert(.maskCommand)
            case "opt": f.insert(.maskAlternate)
            case "ctrl": f.insert(.maskControl)
            case "shift": f.insert(.maskShift)
            case "fn": f.insert(.maskSecondaryFn)
            default: break
            }
        }
        return f
    }

    static let arrows: Set<String> = ["left", "right", "up", "down"]
    static let named: [String: CGKeyCode] = [
        "return": 36, "tab": 48, "space": 49, "backspace": 51, "esc": 53, "delete": 117,
        "left": 123, "right": 124, "down": 125, "up": 126,
        "home": 115, "end": 119, "pageup": 116, "pagedown": 121,
        "f1": 122, "f2": 120, "f3": 99, "f4": 118, "f5": 96, "f6": 97, "f7": 98, "f8": 100,
        "f9": 101, "f10": 109, "f11": 103, "f12": 111,
        "f13": 105, "f14": 107, "f15": 113, "f16": 106, "f17": 64, "f18": 79, "f19": 80,
        "help": 114, "fn": fnKey,
        "kp0": 82, "kp1": 83, "kp2": 84, "kp3": 85, "kp4": 86, "kp5": 87, "kp6": 88, "kp7": 89, "kp8": 91, "kp9": 92,
        "kp.": 65, "kp*": 67, "kp+": 69, "kpclear": 71, "kp/": 75, "kpenter": 76, "kp-": 78, "kp=": 81,
    ]
    static let fnKey: CGKeyCode = 63 // kVK_Function, the 🌐 key
    static let keypad: Set<CGKeyCode> = [65, 67, 69, 71, 75, 76, 78, 81, 82, 83, 84, 85, 86, 87, 88, 89, 91, 92]
    static let chars: [Character: CGKeyCode] = [
        "a": 0, "s": 1, "d": 2, "f": 3, "h": 4, "g": 5, "z": 6, "x": 7, "c": 8, "v": 9, "b": 11,
        "q": 12, "w": 13, "e": 14, "r": 15, "y": 16, "t": 17, "1": 18, "2": 19, "3": 20, "4": 21,
        "6": 22, "5": 23, "=": 24, "9": 25, "7": 26, "-": 27, "8": 28, "0": 29, "]": 30, "o": 31,
        "u": 32, "[": 33, "i": 34, "p": 35, "l": 37, "j": 38, "'": 39, "k": 40, ";": 41, "\\": 42,
        ",": 43, "/": 44, "n": 45, "m": 46, ".": 47, "`": 50, " ": 49,
    ]
    /// The characters Shift makes on a US keyboard, and the key they're on.
    static let shifted: [Character: Character] = [
        "!": "1", "@": "2", "#": "3", "$": "4", "%": "5", "^": "6", "&": "7", "*": "8", "(": "9", ")": "0",
        "_": "-", "+": "=", "{": "[", "}": "]", "|": "\\", ":": ";", "\"": "'", "<": ",", ">": ".", "?": "/", "~": "`",
    ]

    /// The US key a character is on, and whether it needs Shift.
    static func keyFor(_ ch: Character) -> (CGKeyCode, Bool)? {
        if let c = chars[ch] { return (c, false) }
        if ch.isUppercase, let l = ch.lowercased().first, let c = chars[l] { return (c, true) }
        if let b = shifted[ch], let c = chars[b] { return (c, true) }
        return nil
    }
}

/// The Mac's current keyboard layout, read backwards: which key (and whether Shift) makes
/// each character. Shortcuts use it so ⌘A is "a" on AZERTY or QWERTZ too.
struct KeyLayout {
    var plain: [Character: (CGKeyCode, Bool)] = [:] // no modifier, then Shift
    var cmd: [Character: (CGKeyCode, Bool)] = [:]   // with ⌘ (some layouts, e.g. Dvorak-QWERTY ⌘, differ)

    /// Reads the current layout. Text Input Sources must be used on the main thread.
    /// nil when the layout has no key data (then shortcuts use the US keys).
    static func current() -> KeyLayout? {
        dispatchPrecondition(condition: .onQueue(.main))
        guard let src = TISCopyCurrentKeyboardLayoutInputSource()?.takeRetainedValue(),
              let ptr = TISGetInputSourceProperty(src, kTISPropertyUnicodeKeyLayoutData) else { return nil }
        let data = Unmanaged<CFData>.fromOpaque(ptr).takeUnretainedValue()
        guard let bytes = CFDataGetBytePtr(data) else { return nil }
        let kb = UnsafeRawPointer(bytes).assumingMemoryBound(to: UCKeyboardLayout.self)
        let kbType = UInt32(LMGetKbdType())
        func read(_ mods: UInt32, into map: inout [Character: (CGKeyCode, Bool)], shift: Bool) {
            for code in 0..<CGKeyCode(128) where !Input.keypad.contains(code) {
                var dead: UInt32 = 0, len = 0
                var buf = [UniChar](repeating: 0, count: 4)
                let st = UCKeyTranslate(kb, code, UInt16(kUCKeyActionDown), (mods >> 8) & 0xFF, kbType,
                                        OptionBits(1 << kUCKeyTranslateNoDeadKeysBit), &dead, buf.count, &len, &buf)
                guard st == noErr, len > 0 else { continue }
                let s = String(utf16CodeUnits: buf, count: len)
                guard s.count == 1, let ch = s.first,
                      !ch.unicodeScalars.contains(where: { $0.value < 0x20 || $0.value == 0x7f }) else { continue }
                if map[ch] == nil { map[ch] = (code, shift) } // the first key wins, unshifted before Shift
            }
        }
        var l = KeyLayout()
        read(0, into: &l.plain, shift: false)
        read(UInt32(shiftKey), into: &l.plain, shift: true)
        read(UInt32(cmdKey), into: &l.cmd, shift: false)
        read(UInt32(cmdKey | shiftKey), into: &l.cmd, shift: true)
        return l
    }
}

/// Re-reads the layout for the input thread. Called at start, when a viewer starts, and
/// whenever the Mac's input source changes.
func refreshKeyLayout() {
    let l = KeyLayout.current()
    inputQ.async { input.layout = l }
}

// MARK: - Commands

let capture = Capture()
let input = Input()
let inputQ = DispatchQueue(label: "input", qos: .userInteractive)

func num(_ v: Any?) -> Double { (v as? NSNumber)?.doubleValue ?? 0 }

/// Clicks from a viewer that points directly (touch, mouse) carry their own position, so
/// they land in the right place even if the move before them was lost or arrives late.
func moveIfGiven(_ c: [String: Any], mods: CGEventFlags) {
    if let x = c["x"] as? NSNumber, let y = c["y"] as? NSNumber { input.moveAbs(x.doubleValue, y.doubleValue, mods: mods) }
}

/// A capture scale from tailreach: 25–100% of the viewer's size, anything else is full size.
func scaleFactor(_ f: Double) -> Double { f.isFinite && f >= 0.25 && f <= 1 ? f : 1 }

func handle(_ c: [String: Any]) {
    let mods = Input.flags(c["m"] as? [String] ?? [])
    switch c["t"] as? String {
    case "start":
        let w = Int(num(c["w"])), h = Int(num(c["h"])), fps = Int(num(c["fps"]))
        if let br = c["br"] as? NSNumber { capture.enc.bitrate = br.intValue }
        let modes = !(c["nomodes"] as? Bool ?? false) // tailreach only (a debug switch)
        capture.q.async { capture.damage.on = modes }
        let localCursor = c["localCursor"] as? Bool ?? false
        let viewer = c["viewer"] as? String ?? "a device"
        let guest = c["guest"] as? String ?? "" // set by tailreach only, never by the viewer
        let viewOnly = c["viewOnly"] as? Bool ?? false
        let second = c["second"] as? Bool ?? false // tailreach only: this helper is a device's second screen
        capture.onlyDisplay = c["only"] as? Bool ?? false // tailreach only
        if capture.onlyDisplay {
            // Input goes to this display from now on, not to whatever this helper showed
            // before its capture has started.
            shownDisplay = CGDirectDisplayID(max(0, min(num(c["display"]), Double(UInt32.max))))
        }
        let display = CGDirectDisplayID(max(0, min(num(c["display"]), Double(UInt32.max))))
        if !AXIsProcessTrusted() {
            event(["t": "warn", "msg": "Accessibility permission is needed for mouse and keyboard control"])
        }
        Task {
            inputQ.async { input.releaseAll() }
            await MainActor.run {
                viewing = true
                lockWatcher.reset()
                refreshKeyLayout()
                cursorWatcher.reset()
                panel.show(viewer: viewer, guest: guest, viewOnly: viewOnly, below: second) // shown before capture starts, so it can be left out of it
                sendDisplays()
            }
            await capture.start(maxW: max(320, w), maxH: max(240, h), fps: (10...120).contains(fps) ? fps : 60,
                                cursor: !localCursor, display: display, hevc: c["codec"] as? String == "hevc",
                                sound: c["audio"] as? Bool ?? false, ltr: c["ltr"] as? Bool ?? false,
                                layers: c["layers"] as? Bool ?? false, tiles: c["tiles"] as? Bool ?? false,
                                scale: scaleFactor(num(c["scale"])))
        }
    case "watchers": // sent by tailreach only (never forwarded from a viewer): how many watch alongside
        let n = Int(num(c["n"]))
        DispatchQueue.main.async { panel.setWatchers(n) }
    case "stop":
        inputQ.async { input.releaseAll() }
        Task {
            await capture.stop()
            await MainActor.run { viewing = false; panel.hide() }
        }
    case "release": inputQ.async { input.releaseAll() }
    case "kf": capture.requestKeyframe()
    case "ltrack": capture.ackLTR(Int(num(c["tok"])))
    case "ltrfix": capture.repairLoss()
    case "tilecredit": capture.tileCredit(Int(num(c["bytes"]))) // tailreach only (never forwarded from a viewer)
    case "tilereset": capture.resendTiles()                      // tailreach only, on the viewer's ask
    case "tiles": if c["on"] as? Bool == false { capture.stopTiles() } // tailreach only
    case "resend": capture.resendConfig()
    case "displays": DispatchQueue.main.async { sendDisplays() }
    case "diag":
        // "ask" comes only from `tailreach doctor --ask` on this Mac (the server strips it from
        // viewers): it puts tailreach in both Privacy lists, and macOS may show its prompt.
        let ask = c["ask"] as? Bool ?? false
        DispatchQueue.main.async {
            if ask {
                _ = CGRequestScreenCaptureAccess()
                _ = AXIsProcessTrustedWithOptions([kAXTrustedCheckOptionPrompt.takeUnretainedValue() as String: true] as CFDictionary)
            }
            event(["t": "diag", "accessibility": AXIsProcessTrusted(), "screen": CGPreflightScreenCaptureAccess()])
        }
    case "br": capture.setBitrate(Int(num(c["bps"])))
    case "hold": capture.hold(ms: num(c["ms"])) // sent by tailreach only (never forwarded from a viewer)
    case "scale": let f = scaleFactor(num(c["f"])); Task { await capture.setScale(f) }
    case "abs": inputQ.async { input.moveAbs(num(c["x"]), num(c["y"]), mods: mods) }
    case "rel": inputQ.async { input.moveRel(num(c["dx"]), num(c["dy"]), mods: mods) }
    case "btn": inputQ.async { moveIfGiven(c, mods: mods); input.button(Int(num(c["b"])), down: c["down"] as? Bool ?? false, clicks: Int(num(c["n"])), mods: mods) }
    case "click":
        inputQ.async {
            let b = Int(num(c["b"])), n = max(1, Int(num(c["n"])))
            moveIfGiven(c, mods: mods)
            input.button(b, down: true, clicks: n, mods: mods)
            input.button(b, down: false, clicks: n, mods: mods)
        }
    case "scroll": inputQ.async { input.scroll(num(c["dx"]), num(c["dy"]), phase: c["ph"] as? String, momentum: c["mo"] as? String) }
    case "key": inputQ.async { input.key(c["k"] as? String ?? "", mods: mods, down: c["down"] as? Bool, rep: c["rep"] as? Bool ?? false) }
    case "text": inputQ.async { input.type(c["s"] as? String ?? "") }
    case "media": inputQ.async { input.media(c["k"] as? String ?? "") }
    case "clip-set": DispatchQueue.main.async { clipboard.set(c["s"] as? String ?? "") }
    case "clip-get": DispatchQueue.main.async { clipboard.send(auto: false) }
    default: break
    }
}

// MARK: - Clipboard

final class Clipboard {
    private let pb = NSPasteboard.general
    private var lastCount: Int
    private var timer: Timer?

    init() {
        lastCount = pb.changeCount
        // Tell the viewer when something new is copied on the Mac.
        timer = Timer.scheduledTimer(withTimeInterval: 0.5, repeats: true) { [weak self] _ in
            guard viewing, let self, self.pb.changeCount != self.lastCount else { return }
            self.lastCount = self.pb.changeCount
            self.send(auto: true)
        }
    }

    func set(_ s: String) {
        pb.clearContents()
        pb.setString(s, forType: .string)
        lastCount = pb.changeCount
    }

    func send(auto: Bool) {
        // Never forward secrets that password managers mark as concealed or transient.
        let types = pb.types ?? []
        if types.contains(NSPasteboard.PasteboardType("org.nspasteboard.ConcealedType"))
            || types.contains(NSPasteboard.PasteboardType("org.nspasteboard.TransientType")) { return }
        guard let s = pb.string(forType: .string), !s.isEmpty else { return }
        event(["t": "clip", "s": String(s.prefix(256 * 1024)), "auto": auto])
    }
}

// MARK: - Cursor

/// True while a viewer is attached and capture is running. Watchers idle otherwise.
var viewing = false

/// Sends the cursor's position (60 Hz, on change) and its current shape (on change),
/// so the viewer can draw it locally with no round-trip delay.
final class CursorWatcher {
    private var lastPos = CGPoint(x: -1, y: -1)
    private var lastShape = 0
    private var tick = 0
    private var timer: Timer?

    init() {
        timer = Timer.scheduledTimer(withTimeInterval: 1.0 / 60, repeats: true) { [weak self] _ in self?.poll() }
        RunLoop.main.add(timer!, forMode: .common)
    }

    /// Send position and shape again (a viewer just started).
    func reset() { lastPos = CGPoint(x: -1, y: -1); lastShape = 0; tick = 14 }

    private func poll() {
        guard viewing else { return }
        let b = CGDisplayBounds(shownDisplay)
        guard b.width > 0, b.height > 0 else { return }   // the shown display is gone: wait for the next start
        if let p = CGEvent(source: nil)?.location, p != lastPos {
            lastPos = p
            event(["t": "cursor", "x": (p.x - b.minX) / b.width, "y": (p.y - b.minY) / b.height])
        }
        tick += 1
        guard tick % 15 == 0, let cur = NSCursor.currentSystem else { return } // shape: 4×/s
        let img = cur.image
        guard let tiff = img.tiffRepresentation else { return }
        let shape = tiff.hashValue ^ Int(cur.hotSpot.x * 1000) ^ Int(cur.hotSpot.y)
        guard shape != lastShape,
              let rep = NSBitmapImageRep(data: tiff),
              let png = rep.representation(using: .png, properties: [:]) else { return }
        lastShape = shape
        event(["t": "cursorImage", "png": png.base64EncodedString(),
               "w": img.size.width, "h": img.size.height, "hx": cur.hotSpot.x, "hy": cur.hotSpot.y])
    }
}

// MARK: - Displays

/// The display being shown. Input positions and cursor reports are relative to it.
var shownDisplay = CGMainDisplayID()

/// Tells the viewer which displays this Mac has, so it can offer a choice. Main thread.
func sendDisplays() {
    let key = NSDeviceDescriptionKey("NSScreenNumber")
    let list: [[String: Any]] = NSScreen.screens.compactMap { s in
        guard let id = (s.deviceDescription[key] as? NSNumber)?.uint32Value else { return nil }
        return ["id": Int(id), "name": s.localizedName, "main": CGDisplayIsMain(id) != 0,
                "builtin": CGDisplayIsBuiltin(id) != 0, "w": Int(s.frame.width), "h": Int(s.frame.height)]
    }
    event(["t": "displays", "list": list])
}

// MARK: - Lock screen

/// Reports when the Mac locks or unlocks, so the viewer can offer to unlock it.
final class LockWatcher {
    private var last: Bool?
    private var timer: Timer?

    init() {
        timer = Timer.scheduledTimer(withTimeInterval: 0.5, repeats: true) { [weak self] _ in self?.check() }
        check()
    }

    /// Report the current state again (a viewer just started).
    func reset() { last = nil; check() }

    private func check() {
        guard viewing else { return }
        let d = CGSessionCopyCurrentDictionary() as? [String: Any]
        let locked = (d?["CGSSessionScreenIsLocked"] as? Bool) ?? false
        if locked != last {
            last = locked
            event(["t": "lock", "locked": locked])
        }
    }
}

// MARK: - Entry

let args = CommandLine.arguments
func arg(_ name: String) -> String? {
    guard let i = args.firstIndex(of: name), i + 1 < args.count else { return nil }
    return args[i + 1]
}

if let sock = arg("--settings") {
    runSettings(socketPath: sock) // never returns
}
if let sock = arg("--menubar") {
    runMenuBar(socketPath: sock) // never returns
}

// Only tailreach may start the capture side. Run any other way (by hand from a terminal),
// macOS would credit the screen recording to that app (Terminal, Warp, …) and show it as
// "sharing" with no Stop that works, so refuse unless our own parent launched us.
if ProcessInfo.processInfo.environment["TAILREACH_PARENT"] != String(getppid()) {
    FileHandle.standardError.write("tailreach-capture is started by tailreach; don't run it directly.\n".data(using: .utf8)!)
    exit(2)
}

let app = NSApplication.shared
app.setActivationPolicy(.accessory) // no Dock icon, no menu bar
let clipboard = Clipboard()
let lockWatcher = LockWatcher()
let cursorWatcher = CursorWatcher()
let panel = SharePanel {
    event(["t": "stop-request"]) // tailreach ends the session and this process
}
// A display plugged in or removed: let the viewer update its list.
NotificationCenter.default.addObserver(forName: NSApplication.didChangeScreenParametersNotification, object: nil, queue: .main) { _ in
    if viewing { sendDisplays() }
}
// Switching keyboard layout on the Mac: re-read it for shortcuts. Delivered right away, as
// this background app is never "active" (a plain observer would be held back until it is).
refreshKeyLayout()
CFNotificationCenterAddObserver(CFNotificationCenterGetDistributedCenter(), nil, { _, _, _, _, _ in
    DispatchQueue.main.async { refreshKeyLayout() }
}, kTISNotifySelectedKeyboardInputSourceChanged, nil, .deliverImmediately)
// Warm up ScreenCaptureKit while idle, so the first frame comes quickly. (No capture yet.)
Task { _ = try? await SCShareableContent.excludingDesktopWindows(false, onScreenWindowsOnly: true) }

// No permission prompts from here: macOS attributes them to tailreach and asks on its
// own when something is actually missing. Just report it so the viewer can say so.
if !AXIsProcessTrusted() {
    event(["t": "warn", "msg": "Accessibility permission is needed for mouse and keyboard control"])
}

Thread {
    while let line = readLine(strippingNewline: true) {
        guard let d = line.data(using: .utf8),
              let obj = try? JSONSerialization.jsonObject(with: d) as? [String: Any] else { continue }
        handle(obj)
    }
    // stdin closed: session over (or tailreach quit). End the capture session properly
    // before exiting, so macOS clears its screen-recording indicator.
    let done = DispatchSemaphore(value: 0)
    Task { await capture.stop(); done.signal() }
    _ = done.wait(timeout: .now() + 1.5)
    log("exited cleanly")
    exit(0)
}.start()

app.run()
