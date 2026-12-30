
# video-orchestrator

HTTP server for MP4 upload and HLS file serving, backed by PostgreSQL.

## Prerequisites

Docker, Git, Go 1.26. Copy `.env.example` to `.env` and fill in the values.

## How it works

1. Client uploads a MP4 via `POST /jobs`
2. The job is saved in PostgreSQL with status `PENDING`
3. `video_segmenter` picks up the file and generates HLS segments
4. The watcher detects `index.m3u8` and marks the job as `DONE`
5. HLS files are served via `GET /streams/video/:id/:filename`

## Installing

```bash
git clone git@github.com:M2G/video-orchestrator.git
cd video-orchestrator
cp .env.example .env
docker compose up
```

## Build

```bash
make build
```

## Running the tests

```bash
go test ./internal/...
```

## API Endpoints

### Upload a video
- Path: `/jobs`
- Method: `POST`
- Body: `multipart/form-data` with a `.mp4` file
- Response: `201`

### Get job status
- Path: `/jobs/{id}`
- Method: `GET`
- Response: `200`

### Serve HLS file
- Path: `/streams/video/{id}/{filename}`
- Method: `GET`
- Response: `200`

## Environment variables

- `DATABASE_URL` : PostgreSQL connection string
- `UPLOAD_DIR` : Directory where MP4 files are saved
- `STREAMS_DIR` : Directory watched for HLS output
- `HTTP_ADDR` : HTTP server address (default `:8181`)
- `LOG_LEVEL` : Log level: debug, info, warn, error (default `info`)
- `MAX_CONCURRENT_UPLOADS` : simultaneous uploads accepted, `429` + `Retry-After` beyond (default `4`)
- `API_KEY` : if set, the `X-API-Key` header is required on `/jobs/*` (HLS files stay public); empty = open API
- `REDIS_ADDR` : Redis address for the cleaner lock (without it, an in-memory lock is used)
- `CLEANER_DRY_RUN` : `true` by default: the cleaner only logs what it would delete
- `CLEANER_RETENTION` (`168h`), `CLEANER_INTERVAL` (`1h`), `CLEANER_MAX_PER_RUN` (`50`), `CLEANER_MAX_RATIO` (`0.5`), `CLEANER_TRASH_TTL` (`24h`)

## Cleaner

DONE jobs older than `CLEANER_RETENTION` are purged: the HLS directory and the original `{id}.mp4` are moved to a `.trash/` folder (deleted for good after `CLEANER_TRASH_TTL`), then the row is deleted. Safeguards: dry-run by default, minimum retention of 1 h, per-run cap, run cancelled if more than `CLEANER_MAX_RATIO` of the jobs are eligible, symlinks never followed, Redis lock (nothing is deleted if the lock fails).

## Checks

```bash
make lint        # golangci-lint
make test-race   # go test -race
```

## Stack

- Go 1.26
- PostgreSQL 18
- sqlc + pgx/v5
- logrus