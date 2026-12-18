#!/usr/bin/env python3
"""A playlist of three test channels for bench.py, on port 8091.

lab.py
  /list.m3u      the playlist, with the Mac's LAN address
  /ch1 … /ch3    a live MPEG-TS test picture and tone, made by ffmpeg for
                 each client at real-time speed
"""
import http.server, socketserver, subprocess

lan = subprocess.check_output(["ipconfig", "getifaddr", "en0"], text=True).strip()
port = 8091


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/list.m3u":
            body = "#EXTM3U\n" + "".join(f"#EXTINF:-1,Test {i}\nhttp://{lan}:{port}/ch{i}\n" for i in (1, 2, 3))
            self.send_response(200)
            self.send_header("Content-Type", "audio/x-mpegurl")
            self.end_headers()
            self.wfile.write(body.encode())
            return
        if self.path not in ("/ch1", "/ch2", "/ch3"):
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header("Content-Type", "video/mp2t")
        self.end_headers()
        ff = subprocess.Popen(["ffmpeg", "-loglevel", "error", "-re", "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=25",
                               "-f", "lavfi", "-i", "sine=frequency=440", "-c:v", "libx264", "-preset", "ultrafast", "-g", "50",
                               "-c:a", "aac", "-f", "mpegts", "-"], stdout=subprocess.PIPE)
        try:
            while chunk := ff.stdout.read(65536):
                self.wfile.write(chunk)
        except (BrokenPipeError, ConnectionResetError):
            pass
        finally:
            ff.kill()
            ff.wait()

    def log_message(self, *a):
        pass


class Server(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True
    allow_reuse_address = True


Server(("0.0.0.0", port), Handler).serve_forever()
