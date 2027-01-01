package interfaces_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"video-orchestrator/internal/domain"
	"video-orchestrator/internal/interfaces"
)

type cleanerFakeLocker struct {
	err      error
	released int
}

func (f *cleanerFakeLocker) Acquire(context.Context, string, time.Duration) (func(context.Context) error, error) {
	if f.err != nil {
		return nil, f.err
	}
	return func(context.Context) error {
		f.released++
		return nil
	}, nil
}

type cleanerFakePurger struct {
	oldIDs    []int64
	eligible  int64
	total     int64
	deleteErr error
	listErr   error

	listCalls int
	deleted   []int64
}

func (f *cleanerFakePurger) ListOldDone(_ context.Context, _, limit int) ([]int64, error) {
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	if len(f.oldIDs) > limit {
		return f.oldIDs[:limit], nil
	}
	return f.oldIDs, nil
}

func (f *cleanerFakePurger) CountOldDone(context.Context, int) (int64, error) { return f.eligible, nil }

func (f *cleanerFakePurger) CountByStatus(context.Context) (map[string]int64, error) {
	return map[string]int64{"DONE": f.total}, nil
}

func (f *cleanerFakePurger) DeleteDoneJob(_ context.Context, id int64) (bool, error) {
	if f.deleteErr != nil {
		return false, f.deleteErr
	}
	f.deleted = append(f.deleted, id)
	return true, nil
}

func cleanerTestCfg(dir string, dryRun bool) interfaces.CleanerConfig {
	return interfaces.CleanerConfig{
		StreamsDir: dir,
		Interval:   time.Hour,
		Retention:  7 * 24 * time.Hour,
		DryRun:     dryRun,
		MaxPerRun:  50,
		MaxRatio:   0.5,
		TrashTTL:   24 * time.Hour,
	}
}

func cleanerMkJobDirs(t *testing.T, root string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		dir := filepath.Join(root, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, id+".m3u8"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func cleanerPathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func cleanerBuild(t *testing.T, repo *cleanerFakePurger, locker *cleanerFakeLocker, cfg interfaces.CleanerConfig) *interfaces.Cleaner {
	t.Helper()
	c, err := interfaces.NewCleaner(repo, locker, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCleaner_DryRunChangesNothing(t *testing.T) {
	dir := t.TempDir()
	cleanerMkJobDirs(t, dir, "1", "2")
	repo := &cleanerFakePurger{oldIDs: []int64{1, 2}, eligible: 2, total: 2}
	locker := &cleanerFakeLocker{}

	cleanerBuild(t, repo, locker, cleanerTestCfg(dir, true)).RunOnce(context.Background(), noopLogger())

	if len(repo.deleted) != 0 {
		t.Errorf("dry-run must not delete jobs, got %v", repo.deleted)
	}
	for _, id := range []string{"1", "2"} {
		if !cleanerPathExists(filepath.Join(dir, id)) {
			t.Errorf("dry-run must keep directory %s", id)
		}
	}
	if cleanerPathExists(filepath.Join(dir, ".trash")) {
		t.Error("dry-run must not create the trash")
	}
	if locker.released != 1 {
		t.Errorf("lock must be released, got %d", locker.released)
	}
}

func TestCleaner_MovesDirsToTrashAndDeletesJobs(t *testing.T) {
	dir := t.TempDir()
	cleanerMkJobDirs(t, dir, "1", "2", "3")
	repo := &cleanerFakePurger{oldIDs: []int64{1, 2}, eligible: 2, total: 3}

	cleanerBuild(t, repo, &cleanerFakeLocker{}, cleanerTestCfg(dir, false)).RunOnce(context.Background(), noopLogger())

	if len(repo.deleted) != 2 {
		t.Fatalf("expected 2 deleted jobs, got %v", repo.deleted)
	}
	for _, id := range []string{"1", "2"} {
		if cleanerPathExists(filepath.Join(dir, id)) {
			t.Errorf("directory %s must have left the streams dir", id)
		}
	}
	if !cleanerPathExists(filepath.Join(dir, "3")) {
		t.Error("directory 3 must be kept")
	}
	trash, err := os.ReadDir(filepath.Join(dir, ".trash"))
	if err != nil || len(trash) != 2 {
		t.Fatalf("expected 2 entries in the trash, got %v (err=%v)", trash, err)
	}
}

func TestCleaner_RespectsMaxPerRun(t *testing.T) {
	dir := t.TempDir()
	cleanerMkJobDirs(t, dir, "1", "2", "3")
	repo := &cleanerFakePurger{oldIDs: []int64{1, 2, 3}, eligible: 3, total: 3}
	cfg := cleanerTestCfg(dir, false)
	cfg.MaxPerRun = 2

	cleanerBuild(t, repo, &cleanerFakeLocker{}, cfg).RunOnce(context.Background(), noopLogger())

	if len(repo.deleted) != 2 {
		t.Errorf("expected 2 deletions (cap), got %v", repo.deleted)
	}
}

func TestCleaner_SkipsWhenLockHeld(t *testing.T) {
	repo := &cleanerFakePurger{oldIDs: []int64{1}, eligible: 1, total: 1}
	locker := &cleanerFakeLocker{err: domain.ErrLockNotAcquired}

	cleanerBuild(t, repo, locker, cleanerTestCfg(t.TempDir(), false)).RunOnce(context.Background(), noopLogger())

	if repo.listCalls != 0 || len(repo.deleted) != 0 {
		t.Error("nothing must run when the lock is held")
	}
}

func TestCleaner_BlocksWhenTooManyJobsAreEligible(t *testing.T) {
	dir := t.TempDir()
	cleanerMkJobDirs(t, dir, "1")
	// 80 jobs éligibles sur 100 : au-delà du ratio de 0,5
	repo := &cleanerFakePurger{oldIDs: []int64{1}, eligible: 80, total: 100}

	cleanerBuild(t, repo, &cleanerFakeLocker{}, cleanerTestCfg(dir, false)).RunOnce(context.Background(), noopLogger())

	if repo.listCalls != 0 || len(repo.deleted) != 0 {
		t.Error("the safeguard must stop the run before any deletion")
	}
	if !cleanerPathExists(filepath.Join(dir, "1")) {
		t.Error("directory must be kept")
	}
}

func TestCleaner_GuardIgnoredOnSmallDatabases(t *testing.T) {
	dir := t.TempDir()
	cleanerMkJobDirs(t, dir, "1")
	// 5 jobs, tous éligibles : trop peu de jobs pour que le ratio ait un sens
	repo := &cleanerFakePurger{oldIDs: []int64{1}, eligible: 5, total: 5}

	cleanerBuild(t, repo, &cleanerFakeLocker{}, cleanerTestCfg(dir, false)).RunOnce(context.Background(), noopLogger())

	if len(repo.deleted) != 1 {
		t.Errorf("expected 1 deletion, got %v", repo.deleted)
	}
}

func TestCleaner_NeverFollowsSymlinks(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "precious.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "7")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	repo := &cleanerFakePurger{oldIDs: []int64{7}, eligible: 1, total: 1}

	cleanerBuild(t, repo, &cleanerFakeLocker{}, cleanerTestCfg(dir, false)).RunOnce(context.Background(), noopLogger())

	if !cleanerPathExists(filepath.Join(outside, "precious.txt")) {
		t.Fatal("the target of a symlink must never be touched")
	}
	if len(repo.deleted) != 0 {
		t.Errorf("job must be kept when its directory is unexpected, got %v", repo.deleted)
	}
}

func TestCleaner_KeepsGoingWhenDeleteFails(t *testing.T) {
	dir := t.TempDir()
	cleanerMkJobDirs(t, dir, "1")
	repo := &cleanerFakePurger{oldIDs: []int64{1}, eligible: 1, total: 1, deleteErr: errors.New("db down")}
	locker := &cleanerFakeLocker{}

	cleanerBuild(t, repo, locker, cleanerTestCfg(dir, false)).RunOnce(context.Background(), noopLogger())

	if locker.released != 1 {
		t.Error("lock must be released even on error")
	}
}

func TestCleaner_PurgesOnlyExpiredTrashEntries(t *testing.T) {
	dir := t.TempDir()
	trash := filepath.Join(dir, ".trash")
	old := filepath.Join(trash, "5-1") // horodatage 1 ns après 1970 : expiré
	fresh := filepath.Join(trash, fmt.Sprintf("6-%d", time.Now().UnixNano()))
	foreign := filepath.Join(trash, "keep-me")
	for _, p := range []string{old, fresh, foreign} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	repo := &cleanerFakePurger{eligible: 0, total: 0}

	cleanerBuild(t, repo, &cleanerFakeLocker{}, cleanerTestCfg(dir, false)).RunOnce(context.Background(), noopLogger())

	if cleanerPathExists(old) {
		t.Error("expired trash entry must be removed")
	}
	if !cleanerPathExists(fresh) {
		t.Error("recent trash entry must be kept")
	}
	if !cleanerPathExists(foreign) {
		t.Error("entries that do not look like <id>-<ts> must never be removed")
	}
}

func cleanerMkUploads(t *testing.T, root string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := os.WriteFile(filepath.Join(root, id+".mp4"), []byte("video"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCleaner_MovesOriginalUploadToTrash(t *testing.T) {
	streams := t.TempDir()
	uploads := t.TempDir()
	cleanerMkJobDirs(t, streams, "1", "2")
	cleanerMkUploads(t, uploads, "1", "2")
	repo := &cleanerFakePurger{oldIDs: []int64{1}, eligible: 1, total: 2}
	cfg := cleanerTestCfg(streams, false)
	cfg.UploadDir = uploads

	cleanerBuild(t, repo, &cleanerFakeLocker{}, cfg).RunOnce(context.Background(), noopLogger())

	if cleanerPathExists(filepath.Join(uploads, "1.mp4")) {
		t.Error("the original of the purged job must leave the uploads dir")
	}
	if !cleanerPathExists(filepath.Join(uploads, "2.mp4")) {
		t.Error("the original of another job must be kept")
	}
	trash, err := os.ReadDir(filepath.Join(uploads, ".trash"))
	if err != nil || len(trash) != 1 {
		t.Fatalf("expected 1 entry in the uploads trash, got %v (err=%v)", trash, err)
	}
	if got := trash[0].Name(); filepath.Ext(got) != ".del" {
		t.Errorf("trashed upload must not keep a playable .mp4 name, got %s", got)
	}
}

func TestCleaner_MovesOriginalFromDoneSubdir(t *testing.T) {
	streams := t.TempDir()
	uploads := t.TempDir()
	// video_segmenter range le MP4 traité dans uploads/done/
	if err := os.MkdirAll(filepath.Join(uploads, "done"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"1", "2"} {
		if err := os.WriteFile(filepath.Join(uploads, "done", id+".mp4"), []byte("video"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	repo := &cleanerFakePurger{oldIDs: []int64{1}, eligible: 1, total: 2}
	cfg := cleanerTestCfg(streams, false)
	cfg.UploadDir = uploads

	cleanerBuild(t, repo, &cleanerFakeLocker{}, cfg).RunOnce(context.Background(), noopLogger())

	if cleanerPathExists(filepath.Join(uploads, "done", "1.mp4")) {
		t.Error("the original in done/ must be moved to the trash")
	}
	if !cleanerPathExists(filepath.Join(uploads, "done", "2.mp4")) {
		t.Error("the original of another job must be kept")
	}
	if trash, _ := os.ReadDir(filepath.Join(uploads, ".trash")); len(trash) != 1 {
		t.Errorf("expected 1 entry in the uploads trash, got %d", len(trash))
	}
}

func TestCleaner_MissingOriginalUploadIsFine(t *testing.T) {
	streams := t.TempDir()
	uploads := t.TempDir() // video_segmenter a déjà supprimé le MP4
	cleanerMkJobDirs(t, streams, "1")
	repo := &cleanerFakePurger{oldIDs: []int64{1}, eligible: 1, total: 1}
	cfg := cleanerTestCfg(streams, false)
	cfg.UploadDir = uploads

	cleanerBuild(t, repo, &cleanerFakeLocker{}, cfg).RunOnce(context.Background(), noopLogger())

	if len(repo.deleted) != 1 {
		t.Errorf("job must be deleted even without an original upload, got %v", repo.deleted)
	}
}

func TestCleaner_DryRunKeepsOriginalUpload(t *testing.T) {
	streams := t.TempDir()
	uploads := t.TempDir()
	cleanerMkUploads(t, uploads, "1")
	repo := &cleanerFakePurger{oldIDs: []int64{1}, eligible: 1, total: 1}
	cfg := cleanerTestCfg(streams, true)
	cfg.UploadDir = uploads

	cleanerBuild(t, repo, &cleanerFakeLocker{}, cfg).RunOnce(context.Background(), noopLogger())

	if !cleanerPathExists(filepath.Join(uploads, "1.mp4")) || cleanerPathExists(filepath.Join(uploads, ".trash")) {
		t.Error("dry-run must not touch the uploads")
	}
}

func TestCleaner_NeverFollowsUploadSymlink(t *testing.T) {
	streams := t.TempDir()
	uploads := t.TempDir()
	outside := filepath.Join(t.TempDir(), "precious.mp4")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(uploads, "1.mp4")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	repo := &cleanerFakePurger{oldIDs: []int64{1}, eligible: 1, total: 1}
	cfg := cleanerTestCfg(streams, false)
	cfg.UploadDir = uploads

	cleanerBuild(t, repo, &cleanerFakeLocker{}, cfg).RunOnce(context.Background(), noopLogger())

	if !cleanerPathExists(outside) {
		t.Fatal("the target of a symlink must never be touched")
	}
	if len(repo.deleted) != 0 {
		t.Errorf("job must be kept when its upload is unexpected, got %v", repo.deleted)
	}
}

func TestCleaner_PurgesOnlyExpiredUploadTrashEntries(t *testing.T) {
	streams := t.TempDir()
	uploads := t.TempDir()
	trash := filepath.Join(uploads, ".trash")
	if err := os.MkdirAll(trash, 0o755); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(trash, "5-1.mp4.del")
	fresh := filepath.Join(trash, fmt.Sprintf("6-%d.mp4.del", time.Now().UnixNano()))
	foreign := filepath.Join(trash, "keep-me.mp4")
	for _, p := range []string{old, fresh, foreign} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := cleanerTestCfg(streams, false)
	cfg.UploadDir = uploads

	cleanerBuild(t, &cleanerFakePurger{}, &cleanerFakeLocker{}, cfg).RunOnce(context.Background(), noopLogger())

	if cleanerPathExists(old) {
		t.Error("expired upload in the trash must be removed")
	}
	if !cleanerPathExists(fresh) || !cleanerPathExists(foreign) {
		t.Error("recent or foreign entries must be kept")
	}
}

func TestNewCleaner_RejectsUnsafeConfig(t *testing.T) {
	good := cleanerTestCfg(t.TempDir(), true)

	cases := map[string]func(c *interfaces.CleanerConfig){
		"retention too short": func(c *interfaces.CleanerConfig) { c.Retention = time.Second },
		"zero cap":            func(c *interfaces.CleanerConfig) { c.MaxPerRun = 0 },
		"ratio zero":          func(c *interfaces.CleanerConfig) { c.MaxRatio = 0 },
		"ratio above one":     func(c *interfaces.CleanerConfig) { c.MaxRatio = 1.5 },
		"no trash ttl":        func(c *interfaces.CleanerConfig) { c.TrashTTL = 0 },
		"no streams dir":      func(c *interfaces.CleanerConfig) { c.StreamsDir = "" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := good
			mutate(&cfg)
			if _, err := interfaces.NewCleaner(&cleanerFakePurger{}, &cleanerFakeLocker{}, cfg); err == nil {
				t.Error("expected an error")
			}
		})
	}
}
