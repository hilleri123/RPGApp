package core

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path"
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
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}
