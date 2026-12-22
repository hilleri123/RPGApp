package core

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Файлы на диске, в том же /media, что у Python (app/infrastructure/s3_service.py).

// Media — где лежат файлы и как их видно снаружи.
type Media struct {
	Root      string // MEDIA_ROOT
	URLPrefix string // MEDIA_URL_PREFIX
	BaseURL   string // BASE_URL
}

// suffix — расширение, как Path(name).suffix у Python; без него — .bin.
func suffix(filename string) string {
	base := path.Base(strings.ReplaceAll(filename, "\\", "/"))
	if i := strings.LastIndex(base, "."); i > 0 && i < len(base)-1 {
		return base[i:]
	}
	return ".bin"
}

// Save кладёт файл в папку под именем name с меткой времени (новый адрес — браузер не возьмёт старое
// из кэша) и удаляет прежние версии того же имени. Возвращает публичный адрес.
func (m *Media) Save(folder, name string, file *multipart.FileHeader) (string, error) {
	src, err := file.Open()
	if err != nil {
		return "", err
	}
	defer src.Close()
	return m.write(folder, name, suffix(file.Filename), src)
}

// SaveBytes — то же для уже прочитанного содержимого с известным расширением.
func (m *Media) SaveBytes(folder, name, ext string, data []byte) (string, error) {
	return m.write(folder, name, ext, bytes.NewReader(data))
}

func (m *Media) write(folder, name, ext string, src io.Reader) (string, error) {
	if name == "" {
		name = uuid.NewString()
	}
	dir := filepath.Join(m.Root, filepath.FromSlash(folder))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	filename := fmt.Sprintf("%s_%d%s", name, time.Now().UnixMilli(), ext)
	dest := filepath.Join(dir, filename)
	out, err := os.Create(dest)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, src); err != nil {
		out.Close()
		return "", err
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if e.IsDir() || e.Name() == filename {
				continue
			}
			stem := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
			if stem == name || strings.HasPrefix(stem, name+"_") {
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
	return m.BaseURL + m.URLPrefix + "/" + folder + "/" + filename, nil
}

// cardForm — карточка из формы: поле data с JSON и необязательные файлы.
type cardForm struct {
	data  string
	files map[string]*multipart.FileHeader
}

const maxUpload = 64 << 20

// readCardForm разбирает форму карточки (data: str = Form(...), *_file: UploadFile = File(None)).
func readCardForm(r *http.Request, files ...string) (cardForm, error) {
	var f cardForm
	f.files = map[string]*multipart.FileHeader{}
	var err error
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		err = r.ParseMultipartForm(maxUpload)
	} else {
		err = r.ParseForm()
	}
	if err != nil {
		return f, failure{status: http.StatusBadRequest, detail: "There was an error parsing the body"}
	}
	values := r.PostForm
	if r.MultipartForm != nil {
		values = r.MultipartForm.Value
		for _, name := range files {
			if list := r.MultipartForm.File[name]; len(list) > 0 && list[0].Filename != "" {
				f.files[name] = list[0]
			}
		}
	}
	data, ok := values["data"]
	if !ok || len(data) == 0 {
		return f, failure{status: http.StatusUnprocessableEntity, problems: []problem{{
			Type: "missing", Loc: []any{"body", "data"}, Msg: "Field required",
		}}}
	}
	f.data = data[len(data)-1]
	return f, nil
}

// body — JSON из поля data как тело карточки.
func (f cardForm) body() (*Body, error) {
	return parseBody([]byte(f.data))
}

// image — новая картинка: файл, иначе адрес из карточки.
func (s *Server) image(f cardForm, file, folder string, id uuid.UUID, sent *string) (*string, error) {
	if h := f.files[file]; h != nil {
		url, err := s.Media.Save(folder, id.String(), h)
		if err != nil {
			return nil, err
		}
		return &url, nil
	}
	return sent, nil
}
