package web

import (
	"io/fs"
	"net/http"
	"strings"
)

// routesStatic serves the embedded static files under /static/. Owned by WP1, who adds the
// content-hash names and the immutable Cache-Control (§4.12).
func (s *Server) routesStatic() {
	sub, err := fs.Sub(files, "static")
	if err != nil {
		panic(err)
	}
	fileServer := http.StripPrefix("/static/", http.FileServerFS(sub))
	s.public("GET /static/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") { // no directory listings
			http.NotFound(w, r)
			return
		}
		fileServer.ServeHTTP(w, r)
	})
}
