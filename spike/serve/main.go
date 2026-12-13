// serve: static files with Range support and a request log.
package main

import (
	"flag"
	"log"
	"mime"
	"net/http"
)

func main() {
	dir := flag.String("dir", "spike/out", "folder to serve")
	addr := flag.String("addr", ":8091", "listen address")
	flag.Parse()
	mime.AddExtensionType(".m3u8", "application/vnd.apple.mpegurl")
	mime.AddExtensionType(".m4s", "video/iso.segment")
	fs := http.FileServer(http.Dir(*dir))
	log.Fatal(http.ListenAndServe(*addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s range=%q ua=%q", r.Method, r.URL.Path, r.Header.Get("Range"), r.UserAgent())
		fs.ServeHTTP(w, r)
	})))
}
