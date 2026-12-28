package interfaces

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"video-orchestrator/internal/domain"

	"github.com/sirupsen/logrus"
)

const defaultMaxUploadBytes = 2 << 30 // 2GB

type HTTPServer struct {
	repo           domain.Repository
	uploadDir      string
	streamsDir     string
	log            *logrus.Logger
	server         *http.Server
	mux            *http.ServeMux
	maxUploadBytes int64
	metrics        *Metrics
}

func (h *HTTPServer) SetMaxUploadBytes(n int64) {
	h.maxUploadBytes = n
}

// SetMetrics active la mesure de chaque requête (middleware). À appeler avant Start.
func (h *HTTPServer) SetMetrics(m *Metrics) {
	h.metrics = m
	h.server.Handler = m.Middleware(h.mux)
}

func NewHTTPServer(repo domain.Repository, uploadDir string, streamsDir string, log *logrus.Logger) *HTTPServer {
	h := &HTTPServer{
		repo:           repo,
		uploadDir:      uploadDir,
		streamsDir:     streamsDir,
		log:            log,
		maxUploadBytes: defaultMaxUploadBytes,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /test", h.test)
	mux.HandleFunc("POST /jobs", h.handleUpload)
	mux.HandleFunc("GET /jobs/{id}", h.handleGetJob)
	mux.HandleFunc("GET /jobs/{id}/download", h.handleDownload)
	mux.HandleFunc("GET /streams/video/{id}/{filename}", h.handleServeFile)

	h.mux = mux
	h.server = &http.Server{
		Handler: mux,
		// pas de ReadTimeout/WriteTimeout globaux : ils couperaient les uploads et téléchargements de plusieurs Go
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	return h
}

func (h *HTTPServer) test(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(http.StatusOK)
}

// Handler renvoie le handler racine (utile pour les tests).
func (h *HTTPServer) Handler() http.Handler { return h.server.Handler }

func (h *HTTPServer) Start(addr string) error {
	h.server.Addr = addr
	h.log.WithField("addr", addr).Info("http_server_started")
	return h.server.ListenAndServe()
}

func (h *HTTPServer) Stop(ctx context.Context) error {
	return h.server.Shutdown(ctx)
}

func (h *HTTPServer) handleUpload(w http.ResponseWriter, r *http.Request) {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		h.sendError(w, http.StatusBadRequest, "invalid content-type")
		return
	}

	boundary := params["boundary"]
	if boundary == "" {
		h.sendError(w, http.StatusBadRequest, "missing boundary")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, h.maxUploadBytes)
	mr := multipart.NewReader(r.Body, boundary)
	part, err := mr.NextPart()
	if err != nil {
		h.sendError(w, http.StatusBadRequest, "invalid multipart")
		return
	}
	defer part.Close()

	originalFilename := part.FileName()
	if !strings.HasSuffix(originalFilename, ".mp4") {
		h.sendError(w, http.StatusBadRequest, "only MP4 files are accepted")
		return
	}

	// écriture dans un fichier temporaire : le préfixe "." et l'extension
	// .tmp-... empêchent video_segmenter de le prendre pendant l'upload
	tempPath := filepath.Join(h.uploadDir, fmt.Sprintf(".tmp-%d.part", time.Now().UnixNano()))
	f, err := os.Create(tempPath)
	if err != nil {
		h.sendError(w, http.StatusInternalServerError, "failed to create file")
		return
	}

	if _, err := io.Copy(f, part); err != nil {
		f.Close()
		os.Remove(tempPath)

		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			h.sendError(w, http.StatusRequestEntityTooLarge, "file too large (max 2GB)")
			return
		}

		h.sendError(w, http.StatusInternalServerError, "failed to write file")
		return
	}
	if err := f.Close(); err != nil {
		os.Remove(tempPath)
		h.sendError(w, http.StatusInternalServerError, "failed to write file")
		return
	}

	// le job donne l'ID dont on a besoin pour nommer le fichier final
	job, err := h.repo.CreateJob(r.Context(), originalFilename)
	if err != nil {
		os.Remove(tempPath)
		h.sendError(w, http.StatusInternalServerError, "failed to create job")
		return
	}

	// video_segmenter produira alors streams/{id}/{id}.m3u8
	finalPath := filepath.Join(h.uploadDir, fmt.Sprintf("%d.mp4", job.ID))
	if err := os.Rename(tempPath, finalPath); err != nil {
		os.Remove(tempPath)
		h.sendError(w, http.StatusInternalServerError, "failed to finalize upload")
		return
	}

	h.metrics.JobCreated()
	h.log.WithField("job_id", job.ID).Info("job_created")
	h.sendJSON(w, http.StatusCreated, map[string]any{
		"job_id":   job.ID,
		"filename": job.Filename,
	})
}

func (h *HTTPServer) handleGetJob(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		h.sendError(w, http.StatusBadRequest, "invalid job id")
		return
	}

	job, err := h.repo.GetJobByID(r.Context(), id)
	if err != nil {
		h.sendJobError(w, id, err)
		return
	}

	h.sendJSON(w, http.StatusOK, map[string]any{
		"job_id":   job.ID,
		"filename": job.Filename,
		"status":   job.Status,
	})
}

// handleDownload renvoie un zip du contenu produit (playlist .m3u8 + segments .ts)
// d'un job termine. Le zip est ecrit en flux, sans fichier temporaire.
func (h *HTTPServer) handleDownload(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		h.sendError(w, http.StatusBadRequest, "invalid job id")
		return
	}

	job, err := h.repo.GetJobByID(r.Context(), id)
	if err != nil {
		h.sendJobError(w, id, err)
		return
	}

	if job.Status != domain.StatusDone {
		h.sendError(w, http.StatusConflict, "job not done")
		return
	}

	dir := filepath.Join(h.streamsDir, strconv.FormatInt(id, 10))
	entries, err := os.ReadDir(dir)
	if err != nil {
		h.sendError(w, http.StatusNotFound, "no content for this job")
		return
	}

	name := strings.TrimSuffix(job.Filename, ".mp4") + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))

	zw := zip.NewWriter(w)
	for _, entry := range entries {
		ext := filepath.Ext(entry.Name())
		// memes types que ceux servis par handleServeFile
		if entry.IsDir() || (ext != ".m3u8" && ext != ".ts") {
			continue
		}

		if err := h.addToZip(zw, filepath.Join(dir, entry.Name()), entry.Name()); err != nil {
			h.log.WithError(err).WithField("job_id", id).Error("zip_failed")
			return
		}
	}

	if err := zw.Close(); err != nil {
		h.log.WithError(err).WithField("job_id", id).Error("zip_close_failed")
	}
}

func (h *HTTPServer) addToZip(zw *zip.Writer, path, name string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	// Store : les segments .ts sont deja compresses, Deflate ne ferait que perdre du temps
	zf, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
	if err != nil {
		return err
	}

	_, err = io.Copy(zf, f)
	return err
}

func (h *HTTPServer) handleServeFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	filename := r.PathValue("filename")

	ext := filepath.Ext(filename)
	switch ext {
	case ".m3u8":
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	case ".ts":
		w.Header().Set("Content-Type", "video/mp2t")
	default:
		h.sendError(w, http.StatusForbidden, "file type not allowed")
		return
	}

	filePath := filepath.Join(h.streamsDir, id, filename)
	w.Header().Set("Cache-Control", "public, max-age=31536000")
	http.ServeFile(w, r, filePath)
}

// sendJobError : 404 seulement si le job n'existe pas, 500 pour toute autre erreur (base indisponible...).
func (h *HTTPServer) sendJobError(w http.ResponseWriter, id int64, err error) {
	if errors.Is(err, domain.ErrJobNotFound) {
		h.sendError(w, http.StatusNotFound, "job not found")
		return
	}
	h.log.WithError(err).WithField("job_id", id).Error("get_job_failed")
	h.sendError(w, http.StatusInternalServerError, "internal error")
}

func (h *HTTPServer) sendJSON(w http.ResponseWriter, status int, body interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func (h *HTTPServer) sendError(w http.ResponseWriter, status int, msg string) {
	h.sendJSON(w, status, map[string]string{"error": msg})
}
