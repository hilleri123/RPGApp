package core

import (
	"bytes"
	"encoding/binary"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime/multipart"
	"net/http"
)

// Картинка из запроса на наш диск — app/services/pictures.py: тип по содержимому, а не по имени.

const maxImage = 15 << 20

var (
	pictureTooBig  = failure{status: http.StatusRequestEntityTooLarge, detail: "Картинка больше 15 МБ"}
	pictureUnknown = failure{status: http.StatusUnsupportedMediaType, detail: "Нужна картинка PNG, JPEG, WebP или GIF"}
	pictureTypes   = map[string]string{"png": ".png", "jpeg": ".jpg", "gif": ".gif"}
)

// pictureSuffix — расширение по заголовку файла, как Image.open у PIL; "" — не картинка.
func pictureSuffix(raw []byte) string {
	if len(raw) >= 20 && string(raw[0:4]) == "RIFF" && string(raw[8:12]) == "WEBP" {
		chunk := string(raw[12:16])
		if chunk == "VP8 " || chunk == "VP8L" || chunk == "VP8X" {
			if binary.LittleEndian.Uint32(raw[16:20]) > 0 {
				return ".webp"
			}
		}
		return ""
	}
	_, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return ""
	}
	return pictureTypes[format]
}

func (s *Server) savePicture(file *multipart.FileHeader, folder, name string) (string, error) {
	src, err := file.Open()
	if err != nil {
		return "", err
	}
	defer src.Close()
	raw, err := io.ReadAll(io.LimitReader(src, maxImage+1))
	if err != nil {
		return "", err
	}
	if len(raw) > maxImage {
		return "", pictureTooBig
	}
	ext := pictureSuffix(raw)
	if ext == "" {
		return "", pictureUnknown
	}
	return s.Media.SaveBytes(folder, name, ext, raw)
}
