// Usage: swift spike/frames.swift <url> [start=26] [seconds=10]; prints decoded frame sizes over time (format-change check).
import AVFoundation
let item = AVPlayerItem(url: URL(string: CommandLine.arguments[1])!)
let output = AVPlayerItemVideoOutput(pixelBufferAttributes: [kCVPixelBufferPixelFormatTypeKey as String: kCVPixelFormatType_32BGRA])
item.add(output)
let player = AVPlayer(playerItem: item); player.isMuted = true
func wait(_ s: Double) { RunLoop.main.run(until: Date().addingTimeInterval(s)) }
while item.status == .unknown { wait(0.2) }
guard item.status == .readyToPlay else { print("FAIL \(String(describing: item.error))"); exit(1) }
let start = Double(CommandLine.arguments.count > 2 ? CommandLine.arguments[2] : "26")!
var done = false
player.seek(to: CMTime(seconds: start, preferredTimescale: 600), toleranceBefore: .zero, toleranceAfter: .zero) { _ in done = true }
while !done { wait(0.1) }
player.play()
var frames = 0
let seconds = Double(CommandLine.arguments.count > 3 ? CommandLine.arguments[3] : "10")!
for _ in 0..<Int(seconds * 4) {
    wait(0.25)
    let t = item.currentTime()
    if output.hasNewPixelBuffer(forItemTime: t), let pb = output.copyPixelBuffer(forItemTime: t, itemTimeForDisplay: nil) {
        frames += 1
        if frames % 12 == 1 { print(String(format: "t=%.2f frame=%dx%d", t.seconds, CVPixelBufferGetWidth(pb), CVPixelBufferGetHeight(pb))) }
    }
}
print("frames=\(frames) error=\(String(describing: item.error))")
