# A live HLS playlist for docs/research/2026-12-17-hls-with-ffmpeg.md. It serves the
# segments of two streams made with ffmpeg's HLS muxer (www/v0_*.ts, www/sa/s0_*.ts).
# A live HLS playlist over pre-made segments: a window of 4, one more every 2 s.
# Segment 5 answers 404; after segment 6 a discontinuity to another encode.
import http.server, sys, time, os
T0 = time.time()
segs = ["v0_%03d.ts" % i for i in range(7)] + ["sa/s0_%03d.ts" % i for i in range(9)]
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, fmt, *a): sys.stderr.write("REQ %s %s\n" % (self.path, a[1] if len(a) > 1 else ""))
    def do_GET(self):
        n = min(len(segs), 4 + int((time.time() - T0) / 2))
        if self.path.startswith("/live.m3u8"):
            first = max(0, n - 4)
            body = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n" % first
            for i in range(first, n):
                if i == 7: body += "#EXT-X-DISCONTINUITY\n"
                body += "#EXTINF:2.0,\nseg/%d.ts\n" % i
            if n == len(segs): body += "#EXT-X-ENDLIST\n"
            b = body.encode(); self.send_response(200); self.send_header("Content-Type", "application/vnd.apple.mpegurl")
        else:
            i = int(self.path.split("/")[-1].split(".")[0])
            if i == 5: self.send_response(404); self.end_headers(); return
            b = open(os.path.join("www", segs[i]), "rb").read(); self.send_response(200); self.send_header("Content-Type", "video/mp2t")
        self.send_header("Content-Length", str(len(b))); self.end_headers(); self.wfile.write(b)
http.server.ThreadingHTTPServer(("127.0.0.1", 8766), H).serve_forever()
