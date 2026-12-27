package core

import (
	"errors"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Файлы /media — картинки, музыка, выгрузки. У Python их раздаёт StaticFiles (app/main.py) без входа:
// ссылка на файл и есть пропуск. Go раздаёт тот же том сам, с перемоткой (Range) и If-Modified-Since.

func (s *Server) mediaRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /media/{file...}", s.serveMedia)
}

func (s *Server) serveMedia(w http.ResponseWriter, r *http.Request) {
	if s.Media == nil {
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	name := strings.TrimPrefix(path.Clean("/"+r.PathValue("file")), "/")
	if name == "" || name == "." {
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	// os.Root не выпускает за пределы тома ни через «..», ни по ссылке наружу — как follow_symlink=False.
	root, err := os.OpenRoot(s.Media.Root)
	if err != nil {
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	defer root.Close()
	f, err := root.Open(name)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrPermission) {
			s.Log.Warn("файл /media не открылся", "file", name, "err", err)
		}
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		// Папку StaticFiles без html=True не отдаёт.
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	safeMediaHeaders(w.Header(), info.Name())
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

// safeMediaHeaders — файл из /media не должен стать страницей сайта: его загрузил человек.
// Картинки, звук и PDF открываются как есть, прочее браузер только скачивает.
func safeMediaHeaders(h http.Header, name string) {
	h.Set("X-Content-Type-Options", "nosniff")
	ext := strings.ToLower(filepath.Ext(name))
	kind, _, _ := strings.Cut(mime.TypeByExtension(ext), ";")
	main, _, _ := strings.Cut(kind, "/")
	switch {
	case kind == "image/svg+xml":
		h.Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:")
	case main == "image" || main == "audio" || main == "video" || kind == "application/pdf" || slices.Contains(audioSuffixes, ext):
	default:
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", "attachment")
	}
}
