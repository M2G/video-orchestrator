package interfaces

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"video-orchestrator/internal/domain"

	"github.com/sirupsen/logrus"
)

const (
	defaultMaxUploadBytes = 2 << 30 // 2GB

	// uploads simultanés acceptés ; au-delà : 429
	defaultMaxConcurrentUploads = 4
)

var (
	// identifiant de job : chiffres uniquement
	jobIDPattern = regexp.MustCompile(`^[0-9]+$`)
	// nom de fichier servi : lettres, chiffres, point, tiret, underscore (jamais de "/" ni de "..")
	safeNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

type HTTPServer struct {
	repo           domain.Repository
	uploadDir      string
	streamsDir     string
	log            *logrus.Logger
	server         *http.Server
	mux            *http.ServeMux
	maxUploadBytes int64
	metrics        *Metrics
	apiKey         string        // vide : API ouverte
	uploadSlots    chan struct{} // un jeton par upload en cours
}

// SetAPIKey exige l'en-tête X-API-Key sur /jobs/*. Vide : pas d'authentification. À appeler avant Start.
func (h *HTTPServer) SetAPIKey(key string) { h.apiKey = key }

// SetMaxConcurrentUploads fixe le nombre d'uploads simultanés (au moins 1). À appeler avant Start.
func (h *HTTPServer) SetMaxConcurrentUploads(n int) {
	if n < 1 {
		return
	}
	h.uploadSlots = make(chan struct{}, n)
}

// requireKey protège un handler par la clé d'API (comparaison en temps constant).
func (h *HTTPServer) requireKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.apiKey != "" &&
			subtle.ConstantTimeCompare([]byte(r.Header.Get("X-API-Key")), []byte(h.apiKey)) != 1 {
			h.sendError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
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
		uploadSlots:    make(chan struct{}, defaultMaxConcurrentUploads),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /test", h.test)
	mux.HandleFunc("POST /jobs", h.requireKey(h.handleUpload))
	mux.HandleFunc("GET /jobs/{id}", h.requireKey(h.handleGetJob))
	mux.HandleFunc("GET /jobs/{id}/download", h.requireKey(h.handleDownload))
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

// apiError est une erreur qui sait quel statut HTTP renvoyer.
type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

var (
	errNotMP4         = &apiError{http.StatusBadRequest, "file is not a valid MP4"}
	errTooLarge       = &apiError{http.StatusRequestEntityTooLarge, "file too large (max 2GB)"}
	errWriteFailed    = &apiError{http.StatusInternalServerError, "failed to write file"}
	errTooManyUploads = &apiError{http.StatusTooManyRequests, "too many concurrent uploads"}
)

// sendAPIError répond avec le statut porté par err (500 si err n'est pas une *apiError).
func (h *HTTPServer) sendAPIError(w http.ResponseWriter, err error) {
	var ae *apiError
	if !errors.As(err, &ae) {
		ae = &apiError{http.StatusInternalServerError, "internal error"}
	}
	h.sendError(w, ae.status, ae.msg)
}

// mapTooLarge traduit un dépassement de MaxBytesReader en 413, sinon renvoie fallback.
func mapTooLarge(err error, fallback *apiError) *apiError {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return errTooLarge
	}
	return fallback
}

// acquireUploadSlot réserve une place d'upload. Retourne la fonction qui la libère.
// Fait avant de lire le corps : protège le disque.
func (h *HTTPServer) acquireUploadSlot() (release func(), err error) {
	select {
	case h.uploadSlots <- struct{}{}:
		return func() { <-h.uploadSlots }, nil
	default:
		return nil, errTooManyUploads
	}
}

// firstPart ouvre la première partie du corps multipart.
func (h *HTTPServer) firstPart(w http.ResponseWriter, r *http.Request) (*multipart.Part, error) {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return nil, &apiError{http.StatusBadRequest, "invalid content-type"}
	}
	boundary := params["boundary"]
	if boundary == "" {
		return nil, &apiError{http.StatusBadRequest, "missing boundary"}
	}

	r.Body = http.MaxBytesReader(w, r.Body, h.maxUploadBytes)
	part, err := multipart.NewReader(r.Body, boundary).NextPart()
	if err != nil {
		return nil, &apiError{http.StatusBadRequest, "invalid multipart"}
	}
	if !strings.HasSuffix(part.FileName(), ".mp4") {
		part.Close()
		return nil, &apiError{http.StatusBadRequest, "only MP4 files are accepted"}
	}
	return part, nil
}

// readMP4Head lit les 12 premiers octets et vérifie la signature "ftyp"
// (octets 4 à 7 d'un MP4) : le nom du fichier ne prouve rien.
func readMP4Head(part io.Reader) ([]byte, error) {
	head := make([]byte, 12)
	if _, err := io.ReadFull(part, head); err != nil {
		return nil, mapTooLarge(err, errNotMP4)
	}
	if string(head[4:8]) != "ftyp" {
		return nil, errNotMP4
	}
	return head, nil
}

// saveTemp écrit head puis le reste de part dans un fichier temporaire.
// Le préfixe "." et l'extension .part empêchent video_segmenter de le prendre pendant l'upload.
func (h *HTTPServer) saveTemp(head []byte, part io.Reader) (string, error) {
	tempPath := filepath.Join(h.uploadDir, fmt.Sprintf(".tmp-%d.part", time.Now().UnixNano()))
	f, err := os.Create(tempPath)
	if err != nil {
		return "", &apiError{http.StatusInternalServerError, "failed to create file"}
	}

	_, copyErr := io.Copy(f, io.MultiReader(bytes.NewReader(head), part))
	closeErr := f.Close()
	if copyErr != nil {
		os.Remove(tempPath)
		return "", mapTooLarge(copyErr, errWriteFailed)
	}
	if closeErr != nil {
		os.Remove(tempPath)
		return "", errWriteFailed
	}
	return tempPath, nil
}

// publishUpload crée le job (son ID nomme le fichier final) puis déplace le fichier temporaire.
// video_segmenter produira alors streams/{id}/{id}.m3u8.
func (h *HTTPServer) publishUpload(ctx context.Context, tempPath, filename string) (domain.VideoJob, error) {
	job, err := h.repo.CreateJob(ctx, filename)
	if err != nil {
		os.Remove(tempPath)
		return domain.VideoJob{}, &apiError{http.StatusInternalServerError, "failed to create job"}
	}
	finalPath := filepath.Join(h.uploadDir, fmt.Sprintf("%d.mp4", job.ID))
	if err := os.Rename(tempPath, finalPath); err != nil {
		os.Remove(tempPath)
		return domain.VideoJob{}, &apiError{http.StatusInternalServerError, "failed to finalize upload"}
	}
	return job, nil
}

func (h *HTTPServer) handleUpload(w http.ResponseWriter, r *http.Request) {
	release, err := h.acquireUploadSlot()
	if err != nil {
		w.Header().Set("Retry-After", "5")
		h.sendAPIError(w, err)
		return
	}
	defer release()

	part, err := h.firstPart(w, r)
	if err != nil {
		h.sendAPIError(w, err)
		return
	}
	defer part.Close()

	head, err := readMP4Head(part)
	if err != nil {
		h.sendAPIError(w, err)
		return
	}
	tempPath, err := h.saveTemp(head, part)
	if err != nil {
		h.sendAPIError(w, err)
		return
	}
	job, err := h.publishUpload(r.Context(), tempPath, part.FileName())
	if err != nil {
		h.sendAPIError(w, err)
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

	if err := h.writeZip(w, dir, entries); err != nil {
		h.log.WithError(err).WithField("job_id", id).Error("zip_failed")
	}
}

// isServedFile : mêmes types que ceux servis par handleServeFile.
func isServedFile(entry os.DirEntry) bool {
	if entry.IsDir() {
		return false
	}
	ext := filepath.Ext(entry.Name())
	return ext == ".m3u8" || ext == ".ts"
}

// writeZip écrit dans w un zip des fichiers HLS de dir.
func (h *HTTPServer) writeZip(w io.Writer, dir string, entries []os.DirEntry) error {
	zw := zip.NewWriter(w)
	for _, entry := range entries {
		if !isServedFile(entry) {
			continue
		}
		if err := h.addToZip(zw, filepath.Join(dir, entry.Name()), entry.Name()); err != nil {
			return err
		}
	}
	return zw.Close()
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

	// id et nom viennent de l'URL : {filename} peut contenir "../" une fois décodé (%2f)
	if !jobIDPattern.MatchString(id) {
		h.sendError(w, http.StatusBadRequest, "invalid job id")
		return
	}
	if !safeNamePattern.MatchString(filename) {
		h.sendError(w, http.StatusBadRequest, "invalid filename")
		return
	}

	filePath := filepath.Join(h.streamsDir, id, filename)
	root := filepath.Clean(h.streamsDir) + string(os.PathSeparator)
	if !strings.HasPrefix(filepath.Clean(filePath), root) {
		h.sendError(w, http.StatusNotFound, "file not found")
		return
	}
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
