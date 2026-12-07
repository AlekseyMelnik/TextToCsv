package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

//go:embed index.html
var indexHTML []byte

const maxUploadSize = 200 << 20 // 200 MB

// Обмежуємо кількість одночасних обробок, щоб не вилетіти по пам'яті.
var workers = make(chan struct{}, 2)

func runServer() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /convert", handleConvert)

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      10 * time.Minute,
	}
	log.Println("Сервер запущено на http://localhost:" + port)
	log.Fatal(srv.ListenAndServe())
}

func handleConvert(w http.ResponseWriter, r *http.Request) {
	select {
	case workers <- struct{}{}:
		defer func() { <-workers }()
	case <-r.Context().Done():
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxUploadSize)
	// Великі файли multipart тимчасово кладе на диск — прибираємо їх у будь-якому разі.
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			httpError(w, http.StatusRequestEntityTooLarge, "Архів завеликий (максимум 200 МБ)")
			return
		}
		httpError(w, http.StatusBadRequest, "Не вдалося прочитати завантаження")
		return
	}
	defer r.MultipartForm.RemoveAll()

	file, header, err := r.FormFile("archive")
	if err != nil {
		httpError(w, http.StatusBadRequest, "Файл архіву не передано")
		return
	}
	defer file.Close()

	var buf bytes.Buffer
	processed, fileErrors, err := ProcessZip(file, header.Size, &buf)
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if processed == 0 {
		httpError(w, http.StatusUnprocessableEntity, "Жоден файл не вдалося обробити:\n"+strings.Join(fileErrors, "\n"))
		return
	}

	outName := strings.TrimSuffix(header.Filename, ".zip")
	if outName == "" {
		outName = "output"
	}
	outName += ".csv"

	errJSON, _ := json.Marshal(fileErrors)
	h := w.Header()
	h.Set("Content-Type", "text/csv; charset=utf-8")
	h.Set("Content-Disposition", "attachment; filename=\"output.csv\"; filename*=UTF-8''"+url.PathEscape(outName))
	h.Set("X-Processed", strconv.Itoa(processed))
	h.Set("X-Failed", url.QueryEscape(string(errJSON)))
	h.Set("Access-Control-Expose-Headers", "X-Processed, X-Failed, Content-Disposition")
	w.Write(buf.Bytes())
	log.Printf("Готово: %d файлів, помилок: %d", processed, len(fileErrors))
}

func httpError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	w.Write([]byte(msg))
}
