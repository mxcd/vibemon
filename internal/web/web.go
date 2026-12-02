// Package web is the dashboard, built by `just web-build` from web/ at the repository root into
// dist/ and embedded into the binary (DEP-001). A build without it serves a placeholder page.
package web

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed all:dist
var dist embed.FS

// Handler serves the dashboard: a file of the build when the path names one, else index.html, so
// the app's own routes load the app. Hashed assets are cached for good, index.html never.
func Handler() http.Handler {
	files, _ := fs.Sub(dist, "dist")
	index := "index.html"
	if _, err := fs.Stat(files, index); err != nil {
		index = "placeholder.html"
	}
	server := http.FileServerFS(files)
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		name := strings.TrimPrefix(path.Clean(request.URL.Path), "/")
		if info, err := fs.Stat(files, name); name != "" && err == nil && !info.IsDir() {
			if strings.HasPrefix(name, "assets/") {
				writer.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			server.ServeHTTP(writer, request)
			return
		}
		writer.Header().Set("Cache-Control", "no-cache")
		http.ServeFileFS(writer, request, files, index)
	})
}
