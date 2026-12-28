package interfaces_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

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

	body, contentType := multipartBody(t, "big.mp4", bytes.Repeat([]byte("x"), 4096))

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

	body, contentType := multipartBody(t, "test.mp4", []byte("fake mp4 content"))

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

	body, contentType := multipartBody(t, "holiday.mp4", []byte("fake mp4 content"))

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

	body, contentType := multipartBody(t, "broken.mp4", []byte("fake mp4 content"))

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
