package interfaces_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"video-orchestrator/internal/domain"
	"video-orchestrator/internal/interfaces"
)

var (
	testServer     *httptest.Server
	testUploadDir  string
	testStreamsDir string
	testRepo       *mockRepoHTTP
	testHTTP       *interfaces.HTTPServer
)

// début d'un vrai MP4 : taille (4 octets) + "ftyp" + marque "isom"
func mp4Header() []byte {
	return []byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'}
}

func mp4Content(body string) []byte { return append(mp4Header(), body...) }

func TestMain(m *testing.M) {
	testUploadDir, _ = os.MkdirTemp("", "upload-*")
	testStreamsDir, _ = os.MkdirTemp("", "streams-*")
	defer os.RemoveAll(testUploadDir)
	defer os.RemoveAll(testStreamsDir)

	testRepo = defaultRepoHTTP()
	testHTTP = interfaces.NewHTTPServer(testRepo, testUploadDir, testStreamsDir, noopLogger())
	testServer = httptest.NewServer(testHTTP.Handler())
	defer testServer.Close()

	m.Run()
}

func TestHandleUpload_TooLarge_Returns413(t *testing.T) {
	var created atomic.Bool
	testRepo.createJobFn = func(_ context.Context, filename string) (domain.VideoJob, error) {
		created.Store(true)
		return domain.VideoJob{ID: 1, Filename: filename}, nil
	}
	testHTTP.SetMaxUploadBytes(1024)
	t.Cleanup(func() {
		testHTTP.SetMaxUploadBytes(2 << 30)
		testRepo.createJobFn = defaultRepoHTTP().createJobFn
	})

	body, contentType := multipartBody(t, "big.mp4", append(mp4Header(), bytes.Repeat([]byte("x"), 4096)...))

	resp, err := http.Post(testServer.URL+"/jobs", contentType, body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("expected 413, got %d", resp.StatusCode)
	}
	if created.Load() {
		t.Error("no job must be created for an oversized upload")
	}
	if tmp, _ := filepath.Glob(filepath.Join(testUploadDir, ".tmp-*")); len(tmp) != 0 {
		t.Errorf("temporary files left behind: %v", tmp)
	}
}

func TestHandleUpload_Success(t *testing.T) {
	testRepo.createJobFn = func(_ context.Context, filename string) (domain.VideoJob, error) {
		return domain.VideoJob{ID: 1, Filename: filename}, nil
	}

	body, contentType := multipartBody(t, "test.mp4", mp4Content("fake mp4 content"))

	resp, err := http.Post(testServer.URL+"/jobs", contentType, body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		t.Errorf("expected 201, got %d", resp.StatusCode)
	}

	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if _, ok := result["job_id"]; !ok {
		t.Error("expected job_id in response")
	}
}

func TestHandleUpload_InvalidContentType(t *testing.T) {
	resp, err := http.Post(testServer.URL+"/jobs", "application/json", bytes.NewBufferString("data"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", resp.StatusCode)
	}
}

func TestHandleUpload_NotMP4(t *testing.T) {
	body, contentType := multipartBody(t, "test.avi", []byte("fake avi content"))

	resp, err := http.Post(testServer.URL+"/jobs", contentType, body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", resp.StatusCode)
	}
}

func TestHandleGetJob_Success(t *testing.T) {
	testRepo.getJobByIDFn = func(_ context.Context, id int64) (domain.VideoJobDetails, error) {
		return domain.VideoJobDetails{
			VideoJob: domain.VideoJob{ID: id, Filename: "test.mp4"},
			Status:   domain.StatusPending,
		}, nil
	}

	resp, err := http.Get(testServer.URL + "/jobs/1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}

	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if result["status"] != string(domain.StatusPending) {
		t.Errorf("expected status PENDING, got %v", result["status"])
	}
}

func TestHandleGetJob_NotFound(t *testing.T) {
	testRepo.getJobByIDFn = func(_ context.Context, id int64) (domain.VideoJobDetails, error) {
		return domain.VideoJobDetails{}, fmt.Errorf("%w: %d", domain.ErrJobNotFound, id)
	}

	resp, err := http.Get(testServer.URL + "/jobs/99")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404, got %d", resp.StatusCode)
	}
}

func TestHandleGetJob_DBError_Returns500(t *testing.T) {
	testRepo.getJobByIDFn = func(_ context.Context, id int64) (domain.VideoJobDetails, error) {
		return domain.VideoJobDetails{}, errors.New("connection refused")
	}
	t.Cleanup(func() { testRepo.getJobByIDFn = defaultRepoHTTP().getJobByIDFn })

	resp, err := http.Get(testServer.URL + "/jobs/99")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("expected 500, got %d", resp.StatusCode)
	}
}

func TestHandleServeFile_M3U8(t *testing.T) {
	videoDir := filepath.Join(testStreamsDir, "1")
	if err := os.MkdirAll(videoDir, 0755); err != nil {
		t.Fatal(err)
	}
	m3u8Content := []byte("#EXTM3U\n#EXT-X-VERSION:3\n")
	if err := os.WriteFile(filepath.Join(videoDir, "index.m3u8"), m3u8Content, 0644); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(testServer.URL + "/streams/video/1/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}

	ct := resp.Header.Get("Content-Type")
	if ct != "application/vnd.apple.mpegurl" {
		t.Errorf("expected m3u8 content-type, got %s", ct)
	}

	body, _ := io.ReadAll(resp.Body)
	if !bytes.Contains(body, []byte("#EXTM3U")) {
		t.Error("expected m3u8 content in response")
	}
}

func TestHandleServeFile_NotFound(t *testing.T) {
	resp, err := http.Get(testServer.URL + "/streams/video/99/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404, got %d", resp.StatusCode) // StatusDate -> StatusCode
	}
}

func TestHandleServeFile_ForbiddenExtension(t *testing.T) {
	resp, err := http.Get(testServer.URL + "/streams/video/1/video.mp4")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("expected 403, got %d", resp.StatusCode)
	}
}

func TestHandleUpload_RenamesFileWithJobID(t *testing.T) {
	t.Cleanup(func() { testRepo.createJobFn = defaultRepoHTTP().createJobFn })

	var gotFilename string
	testRepo.createJobFn = func(_ context.Context, filename string) (domain.VideoJob, error) {
		gotFilename = filename
		return domain.VideoJob{ID: 7, Filename: filename}, nil
	}

	body, contentType := multipartBody(t, "holiday.mp4", mp4Content("fake mp4 content"))

	resp, err := http.Post(testServer.URL+"/jobs", contentType, body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d", resp.StatusCode)
	}
	if gotFilename != "holiday.mp4" {
		t.Errorf("expected CreateJob to receive the original filename, got %q", gotFilename)
	}
	if _, err := os.Stat(filepath.Join(testUploadDir, "7.mp4")); err != nil {
		t.Errorf("expected 7.mp4 in upload dir: %v", err)
	}
	if tmp, _ := filepath.Glob(filepath.Join(testUploadDir, ".tmp-*")); len(tmp) != 0 {
		t.Errorf("temporary files left behind: %v", tmp)
	}
}

func TestHandleUpload_CreateJobFails_RemovesTempFile(t *testing.T) {
	t.Cleanup(func() { testRepo.createJobFn = defaultRepoHTTP().createJobFn })

	testRepo.createJobFn = func(_ context.Context, _ string) (domain.VideoJob, error) {
		return domain.VideoJob{}, errors.New("db down")
	}

	body, contentType := multipartBody(t, "broken.mp4", mp4Content("fake mp4 content"))

	resp, err := http.Post(testServer.URL+"/jobs", contentType, body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("expected 500, got %d", resp.StatusCode)
	}
	if tmp, _ := filepath.Glob(filepath.Join(testUploadDir, ".tmp-*")); len(tmp) != 0 {
		t.Errorf("temporary files left behind: %v", tmp)
	}
}

func TestHandleUpload_NotReallyAnMP4(t *testing.T) {
	var created atomic.Bool
	testRepo.createJobFn = func(_ context.Context, filename string) (domain.VideoJob, error) {
		created.Store(true)
		return domain.VideoJob{ID: 1, Filename: filename}, nil
	}
	t.Cleanup(func() { testRepo.createJobFn = defaultRepoHTTP().createJobFn })

	body, contentType := multipartBody(t, "fake.mp4", []byte("this is not a video at all"))

	resp, err := http.Post(testServer.URL+"/jobs", contentType, body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", resp.StatusCode)
	}
	if created.Load() {
		t.Error("no job must be created for a file that is not an MP4")
	}
	if tmp, _ := filepath.Glob(filepath.Join(testUploadDir, ".tmp-*")); len(tmp) != 0 {
		t.Errorf("temporary files left behind: %v", tmp)
	}
}

func TestHandleServeFile_RejectsPathTraversal(t *testing.T) {
	// fichier hors du dossier des flux, atteignable en remontant de deux niveaux
	outside, err := os.CreateTemp(filepath.Dir(testStreamsDir), "evil-*.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	outside.WriteString("#EXTM3U secret")
	outside.Close()
	t.Cleanup(func() { os.Remove(outside.Name()) })

	resp, err := http.Get(testServer.URL + "/streams/video/1/..%2f..%2f" + filepath.Base(outside.Name()))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("path traversal served a file outside the streams dir: %q", body)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", resp.StatusCode)
	}
}

func TestHandleServeFile_RejectsNonNumericID(t *testing.T) {
	resp, err := http.Get(testServer.URL + "/streams/video/abc/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", resp.StatusCode)
	}
}

func newTestServer(t *testing.T, configure func(*interfaces.HTTPServer)) (*httptest.Server, *mockRepoHTTP) {
	t.Helper()
	repo := defaultRepoHTTP()
	srv := interfaces.NewHTTPServer(repo, t.TempDir(), t.TempDir(), noopLogger())
	configure(srv)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, repo
}

func TestAPIKey_RequiredOnJobsRoutes(t *testing.T) {
	ts, _ := newTestServer(t, func(s *interfaces.HTTPServer) { s.SetAPIKey("secret") })

	for _, path := range []string{"/jobs/1", "/jobs/1/download"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET %s without key: expected 401, got %d", path, resp.StatusCode)
		}
	}

	body, contentType := multipartBody(t, "a.mp4", mp4Content("x"))
	resp, err := http.Post(ts.URL+"/jobs", contentType, body)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("POST /jobs without key: expected 401, got %d", resp.StatusCode)
	}
}

func TestAPIKey_AcceptsRightKeyRejectsWrongOne(t *testing.T) {
	ts, _ := newTestServer(t, func(s *interfaces.HTTPServer) { s.SetAPIKey("secret") })

	for key, want := range map[string]int{"secret": http.StatusOK, "wrong": http.StatusUnauthorized, "": http.StatusUnauthorized} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/jobs/1", nil)
		if key != "" {
			req.Header.Set("X-API-Key", key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("key %q: expected %d, got %d", key, want, resp.StatusCode)
		}
	}
}

func TestAPIKey_StreamsStayPublic(t *testing.T) {
	ts, _ := newTestServer(t, func(s *interfaces.HTTPServer) { s.SetAPIKey("secret") })

	resp, err := http.Get(ts.URL + "/streams/video/1/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		t.Error("HLS files must not require the API key (players cannot send it)")
	}
}

func TestAPIKey_DisabledWhenEmpty(t *testing.T) {
	ts, _ := newTestServer(t, func(s *interfaces.HTTPServer) { s.SetAPIKey("") })

	resp, err := http.Get(ts.URL + "/jobs/1")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200 without any key configured, got %d", resp.StatusCode)
	}
}

// openSlowUpload ouvre une connexion brute qui envoie les en-têtes et le début d'un MP4,
// puis s'arrête : le handler reste bloqué dans la copie du fichier, son jeton est pris.
func openSlowUpload(t *testing.T, ts *httptest.Server) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	const boundary = "slowboundary"
	head := "--" + boundary + "\r\n" +
		"Content-Disposition: form-data; name=\"file\"; filename=\"slow.mp4\"\r\n" +
		"Content-Type: application/octet-stream\r\n\r\n"
	start := append([]byte(head), mp4Content("start")...)
	request := "POST /jobs HTTP/1.1\r\n" +
		"Host: test\r\n" +
		"Content-Type: multipart/form-data; boundary=" + boundary + "\r\n" +
		fmt.Sprintf("Content-Length: %d\r\n\r\n", len(start)+1000)
	if _, err := conn.Write(append([]byte(request), start...)); err != nil {
		t.Fatal(err)
	}
	return conn
}

// waitForTempFile attend que le handler ait créé son fichier temporaire : preuve qu'il tient son jeton.
func waitForTempFile(t *testing.T, conn net.Conn, uploadDir string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if files, _ := filepath.Glob(filepath.Join(uploadDir, ".tmp-*.part")); len(files) > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	buf := make([]byte, 512)
	conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	n, _ := conn.Read(buf)
	t.Fatalf("the first upload never started; server replied: %q", buf[:n])
}

func TestHandleUpload_TooManyConcurrentUploads_Returns429(t *testing.T) {
	uploadDir := t.TempDir()
	srv := interfaces.NewHTTPServer(defaultRepoHTTP(), uploadDir, t.TempDir(), noopLogger())
	srv.SetMaxConcurrentUploads(1)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	waitForTempFile(t, openSlowUpload(t, ts), uploadDir)

	body, contentType := multipartBody(t, "second.mp4", mp4Content("x"))
	resp, err := ts.Client().Post(ts.URL+"/jobs", contentType, body)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 while another upload is in progress, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Error("429 must carry a Retry-After header")
	}
}
