// avcheck opens one playback URL (an HLS master playlist or a direct-play
// file) with AVFoundation, headless, and reports whether Apple's player
// accepts it: status, tracks, duration, media selection options, seeks to
// the middle and near the end, every audio and subtitle option, and the
// item's error and access logs, verbatim.
//
//	swiftc -O avcheck.swift -o avcheck && ./avcheck http://127.0.0.1:8080/api/v1/play/ID/TOKEN/hls/master.m3u8
//
// Exit status 1 and a line starting AVCHECK-FAIL when the item fails.
import AVFoundation
import CoreMedia
import CoreVideo
import Foundation

setvbuf(stdout, nil, _IOLBF, 0)
var failures = 0
func say(_ s: String) { print(s) }
func fail(_ s: String) { failures += 1; print("AVCHECK-FAIL \(s)") }

guard CommandLine.arguments.count >= 2, let url = URL(string: CommandLine.arguments[1]) else {
    print("usage: avcheck URL")
    exit(2)
}

func pump(_ seconds: Double) { RunLoop.current.run(until: Date(timeIntervalSinceNow: seconds)) }
func wait(_ timeout: Double, _ done: () -> Bool) -> Bool {
    let end = Date(timeIntervalSinceNow: timeout)
    while Date() < end {
        if done() { return true }
        pump(0.05)
    }
    return done()
}

final class Legible: NSObject, AVPlayerItemLegibleOutputPushDelegate {
    var cues = 0
    var text: [String] = []
    func legibleOutput(_ output: AVPlayerItemLegibleOutput, didOutputAttributedStrings strings: [NSAttributedString],
                       nativeSampleBuffers nativeSamples: [Any], forItemTime itemTime: CMTime) {
        cues += strings.count
        for s in strings where text.count < 3 { text.append(s.string) }
    }
}

let asset = AVURLAsset(url: url)
let item = AVPlayerItem(asset: asset)
let player = AVPlayer(playerItem: item)
player.automaticallyWaitsToMinimizeStalling = false
let vout = AVPlayerItemVideoOutput(pixelBufferAttributes: [kCVPixelBufferPixelFormatTypeKey as String: kCVPixelFormatType_32BGRA])
item.add(vout)
let legible = Legible()
let lout = AVPlayerItemLegibleOutput()
lout.setDelegate(legible, queue: DispatchQueue.main)
item.add(lout)

func dumpLogs(_ label: String) -> Int {
    var bad = 0
    if let log = item.errorLog() {
        for e in log.events {
            bad += 1
            say("  \(label) errorLog: domain=\(e.errorDomain) status=\(e.errorStatusCode) comment=\(e.errorComment ?? "-") uri=\(redact(e.uri ?? "-")) server=\(e.serverAddress ?? "-")")
        }
    }
    if let e = item.error as NSError? {
        bad += 1
        say("  \(label) item.error: \(redact(e.localizedDescription)) domain=\(e.domain) code=\(e.code) reason=\(e.localizedFailureReason ?? "-") underlying=\(redact(String(describing: e.userInfo[NSUnderlyingErrorKey] ?? "-")))")
    }
    return bad
}

func redact(_ s: String) -> String {
    // the signature is a credential of the play session
    var out = s
    if let r = out.range(of: "/api/v1/play/") {
        let rest = out[r.upperBound...]
        let parts = rest.split(separator: "/", maxSplits: 2, omittingEmptySubsequences: false)
        if parts.count >= 3 { out = String(out[..<r.upperBound]) + parts[0] + "/[token]/" + parts[2] }
    }
    return out
}

say("URL \(redact(url.absoluteString))")
guard wait(60, { item.status != .unknown }) else { fail("item status stayed unknown for 60 s"); exit(1) }
if item.status == .failed {
    _ = dumpLogs("open")
    fail("AVPlayerItem failed to load")
    exit(1)
}
guard wait(20, { item.duration.isNumeric }) else { fail("no duration"); exit(1) }
let duration = item.duration.seconds
say("status readyToPlay, duration \(String(format: "%.3f", duration)) s, playable=\(asset.isPlayable), hasProtectedContent=\(asset.hasProtectedContent)")
if !asset.isPlayable { fail("asset.isPlayable is false") }
if !(duration > 0) { fail("duration \(duration)") }

// HLS tracks appear on the player item once playback has begun.
player.play()
_ = wait(15) { !item.tracks.isEmpty }
player.pause()
let tracks: [AVAssetTrack] = asset.tracks.isEmpty ? item.tracks.compactMap { $0.assetTrack } : asset.tracks
var haveVideo = false
for t in tracks {
    var fmts: [String] = []
    for d in t.formatDescriptions {
        let fd = d as! CMFormatDescription
        let sub = CMFormatDescriptionGetMediaSubType(fd)
        let fourcc = String(bytes: [UInt8((sub >> 24) & 255), UInt8((sub >> 16) & 255), UInt8((sub >> 8) & 255), UInt8(sub & 255)], encoding: .macOSRoman) ?? "?"
        fmts.append(fourcc)
    }
    var extra = ""
    if t.mediaType == .video {
        haveVideo = true
        extra = " \(Int(t.naturalSize.width))x\(Int(t.naturalSize.height)) \(String(format: "%.3f", t.nominalFrameRate))fps"
    }
    say("  track \(t.trackID) \(t.mediaType.rawValue) \(fmts.joined(separator: ","))\(extra) lang=\(t.languageCode ?? "-") enabled=\(t.isEnabled) playable=\(t.isPlayable) decodable=\(t.isDecodable)")
    if !t.isPlayable { fail("track \(t.trackID) is not playable") }
}
if !haveVideo { fail("no video track") }

var groups: [(String, AVMediaSelectionGroup)] = []
for (name, ch) in [("audio", AVMediaCharacteristic.audible), ("subtitles", AVMediaCharacteristic.legible)] {
    if let g = asset.mediaSelectionGroup(forMediaCharacteristic: ch) {
        groups.append((name, g))
        say("  selection group \(name): \(g.options.count) options, allowsEmptySelection=\(g.allowsEmptySelection)")
        for o in g.options {
            say("    - \(o.displayName) lang=\(o.extendedLanguageTag ?? o.locale?.identifier ?? "-") type=\(o.mediaType.rawValue) sdh=\(o.hasMediaCharacteristic(.describesMusicAndSoundForAccessibility)) forced=\(o.hasMediaCharacteristic(.containsOnlyForcedSubtitles)) playable=\(o.isPlayable)")
            if !o.isPlayable { fail("\(name) option \(o.displayName) not playable") }
        }
        if let sel = item.currentMediaSelection.selectedMediaOption(in: g) { say("    selected: \(sel.displayName)") }
    } else {
        say("  selection group \(name): none")
    }
}

func advanced(from start: Double, for seconds: Double, label: String) -> Bool {
    player.play()
    let ok = wait(seconds + 25) { player.currentTime().seconds >= start + seconds }
    player.pause()
    if !ok {
        fail("\(label): playback stuck at \(String(format: "%.2f", player.currentTime().seconds)) s (started \(String(format: "%.2f", start)) s), timeControlStatus=\(player.timeControlStatus.rawValue) reason=\(player.reasonForWaitingToPlay?.rawValue ?? "-") item.status=\(item.status.rawValue)")
    }
    return ok
}

func hasFrame(label: String) {
    let t = player.currentTime()
    var shown = CMTime.zero
    if vout.hasNewPixelBuffer(forItemTime: t), let pb = vout.copyPixelBuffer(forItemTime: t, itemTimeForDisplay: &shown) {
        say("  \(label): decoded a \(CVPixelBufferGetWidth(pb))x\(CVPixelBufferGetHeight(pb)) frame at \(String(format: "%.2f", shown.seconds)) s")
    } else {
        // try again after a moment: the output may not have been asked yet
        pump(0.3)
        var shown2 = CMTime.zero
        if let pb = vout.copyPixelBuffer(forItemTime: player.currentTime(), itemTimeForDisplay: &shown2) {
            say("  \(label): decoded a \(CVPixelBufferGetWidth(pb))x\(CVPixelBufferGetHeight(pb)) frame at \(String(format: "%.2f", shown2.seconds)) s")
        } else {
            fail("\(label): no video frame came out of the player item")
        }
    }
}

func seek(to seconds: Double, label: String) {
    var done = false, finished = false
    let t = CMTime(seconds: seconds, preferredTimescale: 600)
    player.seek(to: t, toleranceBefore: .zero, toleranceAfter: .zero) { ok in finished = ok; done = true }
    if !wait(40, { done }) { fail("\(label): seek to \(seconds) s did not complete in 40 s"); return }
    if !finished { fail("\(label): seek to \(seconds) s was not finished (interrupted or failed)") }
    say("  \(label): seeked to \(String(format: "%.2f", seconds)) s, now at \(String(format: "%.2f", player.currentTime().seconds)) s")
    let span = min(2.0, max(0.5, duration - seconds - 0.5))
    if advanced(from: player.currentTime().seconds, for: span, label: label) { hasFrame(label: label) }
}

say("playing from the start")
if advanced(from: 0, for: min(2.0, duration / 2), label: "start") { hasFrame(label: "start") }
seek(to: duration / 2, label: "middle")
seek(to: max(0, duration - 3), label: "near the end")
seek(to: 0.5, label: "back to the start")

for (name, g) in groups {
    for o in g.options {
        item.select(o, in: g)
        pump(0.3)
        seek(to: min(1.0, duration / 2), label: "\(name) option \(o.displayName)")
        if name == "subtitles" {
            say("    legible cues so far: \(legible.cues) \(legible.text)")
        }
    }
    if g.allowsEmptySelection { item.select(nil, in: g) }
}

// the end of the stream is reached
seek(to: max(0, duration - 1.0), label: "last second")
player.play()
var ended = false
let obs = NotificationCenter.default.addObserver(forName: .AVPlayerItemDidPlayToEndTime, object: item, queue: nil) { _ in ended = true }
if !wait(15, { ended }) { fail("never reached the end of the item (at \(String(format: "%.2f", player.currentTime().seconds)) s of \(String(format: "%.2f", duration)) s)") }
NotificationCenter.default.removeObserver(obs)

if let log = item.accessLog() {
    say("  access log: \(log.events.count) events, segments downloaded \(log.events.map { $0.numberOfMediaRequests }.reduce(0, +)), stalls \(log.events.map { $0.numberOfStalls }.reduce(0, +)), indicated bitrate \(log.events.last?.indicatedBitrate ?? 0)")
}
let bad = dumpLogs("final")
if bad > 0 { fail("\(bad) entries in the error log / item error") }
say(failures == 0 ? "AVCHECK-OK" : "AVCHECK-FAILED \(failures)")
exit(failures == 0 ? 0 : 1)
