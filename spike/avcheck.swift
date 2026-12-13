// swift spike/avcheck.swift <url>   — plays, seeks to 10/50/90 %, prints what happened.
import AVFoundation

let item = AVPlayerItem(url: URL(string: CommandLine.arguments[1])!)
let player = AVPlayer(playerItem: item)
player.isMuted = true
func wait(_ s: Double) { RunLoop.main.run(until: Date().addingTimeInterval(s)) }

var waited = 0.0
while item.status == .unknown && waited < 15 { wait(0.2); waited += 0.2 }
guard item.status == .readyToPlay else {
    print("FAIL status=\(item.status.rawValue) error=\(String(describing: item.error))")
    exit(1)
}
player.play()
wait(3)
let dur = item.duration.seconds
print("ready duration=\(dur) tracks=\(item.tracks.compactMap { $0.assetTrack?.mediaType.rawValue }) time=\(player.currentTime().seconds)")
if dur.isFinite {
    for frac in [0.1, 0.5, 0.9] {
        var done = false, ok = false
        player.seek(to: CMTime(seconds: dur * frac, preferredTimescale: 600), toleranceBefore: .zero, toleranceAfter: .zero) { ok = $0; done = true }
        while !done { wait(0.1) }
        wait(1.5)
        print("seek \(frac) ok=\(ok) now=\(player.currentTime().seconds) rate=\(player.rate)")
    }
}
for e in item.errorLog()?.events ?? [] { print("errorLog \(e.errorStatusCode) \(e.errorComment ?? "")") }
print(item.error == nil ? "PASS" : "FAIL \(item.error!)")
