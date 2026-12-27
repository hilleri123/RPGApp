package core

import (
	"io/fs"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"
)

// Картинки — app/routes/images: галерея загруженного и загрузка в general и maps.
// У Python ручка /images/{field} стоит раньше /images/general и /images/maps, поэтому GET
// этих двух тоже уходит в галерею (и отдаёт пусто); так же и здесь.

var imageSuffixes = []string{".jpg", ".jpeg", ".png", ".webp", ".gif", ".svg"}

// Галерея выбора: какие папки показать на «icon», «image», «map» (GALLERY_KINDS).
var galleryKinds = map[string][]string{
	"icon":  {"*/icon"},
	"image": {"*/img", "general"},
	"map":   {"*/map", "maps"},
}

func (s *Server) imageRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /images/{field}", s.gallery)
	mux.HandleFunc("POST /images/general", s.uploadImage("general"))
	mux.HandleFunc("POST /images/maps", s.uploadImage("maps"))
}

func isImageFile(name string) bool {
	return slices.Contains(imageSuffixes, strings.ToLower(suffix(name)))
}

func (s *Server) gallery(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out := []string{}
	patterns, ok := galleryKinds[r.PathValue("field")]
	if !ok {
		write(w, http.StatusOK, out)
		return
	}
	root := s.Media.Root
	type file struct {
		rel   string
		mtime int64
	}
	var files []file
	seen := map[string]bool{}
	for _, pattern := range patterns {
		dirs, _ := filepath.Glob(filepath.Join(root, filepath.FromSlash(pattern)))
		for _, dir := range dirs {
			if st, err := os.Stat(dir); err != nil || !st.IsDir() {
				continue
			}
			_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() || !isImageFile(d.Name()) || seen[p] {
					return nil
				}
				info, err := d.Info()
				if err != nil || !info.Mode().IsRegular() {
					return nil
				}
				rel, err := filepath.Rel(root, p)
				if err != nil {
					return nil
				}
				seen[p] = true
				files = append(files, file{filepath.ToSlash(rel), info.ModTime().UnixNano()})
				return nil
			})
		}
	}
	sort.SliceStable(files, func(i, j int) bool { return files[i].mtime > files[j].mtime })
	for _, f := range files {
		out = append(out, s.Media.BaseURL+s.Media.URLPrefix+"/"+f.rel)
	}
	write(w, http.StatusOK, out)
}

func (s *Server) uploadImage(folder string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.Who(w, r); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		var file *multipart.FileHeader
		if err := r.ParseMultipartForm(maxUpload); err == nil && r.MultipartForm != nil {
			if list := r.MultipartForm.File["file"]; len(list) > 0 {
				file = list[0]
			}
		} else if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			s.answer(w, r, nil, failure{status: http.StatusBadRequest, detail: "There was an error parsing the body"})
			return
		}
		if file == nil {
			s.answer(w, r, nil, failure{status: http.StatusUnprocessableEntity, problems: []problem{{
				Type: "missing", Loc: []any{"body", "file"}, Msg: "Field required"}}})
			return
		}
		if !strings.HasPrefix(file.Header.Get("Content-Type"), "image/") {
			s.answer(w, r, nil, errBadRequest("File must be an image"))
			return
		}
		// Тип называет клиент, а отдаётся файл по расширению: страница под видом картинки не нужна.
		if !isImageFile(file.Filename) {
			s.answer(w, r, nil, errBadRequest("Нужен файл картинки: PNG, JPEG, WebP, GIF или SVG"))
			return
		}
		url, err := s.Media.Save(folder, uuid.NewString(), file)
		s.answer(w, r, url, err)
	}
}
