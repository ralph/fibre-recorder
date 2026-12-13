// Usage: swift spike/seeklive.swift <EVENT playlist url>; seeks back to 2 s in a growing playlist.
import AVFoundation
let item = AVPlayerItem(url: URL(string: CommandLine.arguments[1])!)
let player = AVPlayer(playerItem: item); player.isMuted = true
func wait(_ s: Double) { RunLoop.main.run(until: Date().addingTimeInterval(s)) }
while item.status == .unknown { wait(0.2) }
player.play(); wait(4)
let r = item.seekableTimeRanges.map { $0.timeRangeValue }.last!
print(String(format: "playing at %.1f, seekable %.1f–%.1f, duration=%@", player.currentTime().seconds, r.start.seconds, r.end.seconds, "\(item.duration.seconds)"))
var ok = false, done = false
player.seek(to: CMTime(seconds: 2, preferredTimescale: 600), toleranceBefore: .zero, toleranceAfter: .zero) { ok = $0; done = true }
while !done { wait(0.1) }
wait(2)
print(String(format: "seek back to 2s ok=%@ now=%.1f rate=%.1f", ok ? "yes" : "no", player.currentTime().seconds, player.rate))
