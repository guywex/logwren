// Package web serves the dashboard, which is built from the frontend directory
// into dist and embedded in the binary.
package web

import (
	"embed"
	"errors"
	"io/fs"
	"net/http"
	"strings"
)

//go:embed all:dist
var embedded embed.FS

// The dashboard shows text from logs, which anyone may have written. This
// policy blocks scripts, images and connections from anywhere else, in case
// some of it is ever rendered as HTML.
const contentSecurityPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; " +
	"img-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// SecurityHeaders adds headers that restrict what a browser does with any
// response of the server, not only with the dashboard.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// Handler serves the dashboard.
func Handler() http.Handler {
	dist, err := fs.Sub(embedded, "dist")
	if err != nil {
		panic(err) // the path is a constant
	}
	return handler(dist)
}

func handler(dist fs.FS) http.Handler {
	files := http.FileServerFS(dist)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path != "/" && strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r) // the file server would list the directory
			return
		}
		h := w.Header()
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			// Vite puts a hash of the content in these names.
			h.Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			h.Set("Cache-Control", "no-cache")
		}
		if r.URL.Path == "/" {
			if _, err := fs.Stat(dist, "index.html"); errors.Is(err, fs.ErrNotExist) {
				http.Error(w, "This server was built without the dashboard. Run \"npm run build\" in frontend first.", http.StatusNotFound)
				return
			}
		}
		files.ServeHTTP(w, r)
	})
}
