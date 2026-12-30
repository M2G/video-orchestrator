-- name: CreateJob :one
INSERT INTO video_jobs (
    filename
) VALUES (
             $1
         )
    RETURNING *;

-- name: LockAndMarkProcessing :many
UPDATE video_jobs
SET status    = 'PROCESSING',
    locked_at = now(),
    locked_by = $1
WHERE id IN (
    SELECT id
    FROM video_jobs
    WHERE status = 'PENDING'
      AND (next_retry_at IS NULL OR next_retry_at <= now())
    ORDER BY created_at
    LIMIT $2
    FOR UPDATE SKIP LOCKED
            )
            RETURNING *;

-- name: MarkDone :exec
UPDATE video_jobs
SET status    = 'DONE',
    locked_at = NULL,
    locked_by = NULL,
    updated_at = now()
WHERE id = $1
  AND status <> 'DONE';

-- name: MarkRetry :exec
UPDATE video_jobs
SET retry_count   = retry_count + 1,
    next_retry_at = now() + ($1::int * interval '1 second'),
    status        = 'PENDING',
    locked_at     = NULL,
    locked_by     = NULL,
    updated_at    = now()
WHERE id = $2;

-- name: MarkFailed :exec
UPDATE video_jobs
SET status    = 'FAILED',
    locked_at = NULL,
    locked_by = NULL,
    updated_at = now()
WHERE id = $1;

-- name: MarkPendingFailed :exec
UPDATE video_jobs
SET status = 'FAILED',
    updated_at = now()
WHERE id = $1
  AND status = 'PENDING';

-- name: ListStalePending :many
SELECT id
FROM video_jobs
WHERE status = 'PENDING'
  AND created_at < now() - (sqlc.arg(timeout_minutes)::int * interval '1 minute');

-- name: GetJobByID :one
SELECT *
FROM video_jobs
WHERE id = $1;

-- name: JobExists :one
SELECT EXISTS (
    SELECT 1 FROM video_jobs WHERE id = $1
) AS exists;

-- name: CountByStatus :many
SELECT status, COUNT(*) AS count
FROM video_jobs
GROUP BY status;

-- name: ResetStuckJobs :exec
UPDATE video_jobs
SET status    = 'PENDING',
    locked_at = NULL,
    locked_by = NULL,
    updated_at = now()
WHERE status = 'PROCESSING'
  AND locked_at < now() - interval '10 minutes';

-- name: ListOldDone :many
SELECT id
FROM video_jobs
WHERE status = 'DONE'
  AND updated_at < now() - (sqlc.arg(retention_hours)::int * interval '1 hour')
ORDER BY updated_at
LIMIT sqlc.arg(max_rows)::int;

-- name: CountOldDone :one
SELECT COUNT(*)
FROM video_jobs
WHERE status = 'DONE'
  AND updated_at < now() - (sqlc.arg(retention_hours)::int * interval '1 hour');

-- name: DeleteDoneJob :execrows
DELETE FROM video_jobs
WHERE id = $1
  AND status = 'DONE';
