# Undertow

A small music streaming service: upload a track, have it transcoded to adaptive HLS, and play it back with a waveform, timed comments and live streaming diagnostics. One Go binary that runs on a laptop with no other services, or on Google Cloud.

## Run it

Needs Go 1.27+ and ffmpeg.

```bash
go run ./cmd/server
```

In a second terminal, add four demo tracks (synthesised by `cmd/seed`, so there is no copyrighted music here):

```bash
go run ./cmd/seed
```

Open http://localhost:8080, play something, and open **Stream details**.

## See it adapt to a slow connection

```bash
go run ./cmd/server -data data-slow -throttle-kbps 170 -url-ttl 8s
```

This limits each media response to 170 kbps and makes signed links expire within seconds. Playback should start on 64 kbps and carry on through link renewals.

## Test

```bash
go test -race ./...
```

The tests run the real pipeline: they upload audio over HTTP, wait for the transcode, then have ffmpeg play the signed HLS URL and decode every rendition.

To run the same tests against Postgres instead of SQLite, point them at any empty server:

```bash
TEST_DATABASE_URL="postgres://user@localhost:5432/postgres?sslmode=disable" go test -race ./...
```

The infrastructure checks need Terraform but no Google account:

```bash
terraform -chdir=infra init && terraform -chdir=infra test
```

## Deploy to Google Cloud

Creates a Cloud Run service, a Postgres database and a storage bucket. **This costs money while it exists**, mostly for the database, which runs all the time. Check the [pricing calculator](https://cloud.google.com/products/calculator) and set a budget alert first.

Needs Terraform 1.11+ and the gcloud CLI, signed in with `gcloud auth login` and `gcloud auth application-default login`.

1. Copy `infra/terraform.tfvars.example` to `infra/terraform.tfvars` and fill in your project and email.
2. Create the image repository:

   ```bash
   terraform -chdir=infra init && terraform -chdir=infra apply -target=google_artifact_registry_repository.app
   ```

3. Build the image on Google Cloud, using the same name as `image` in your tfvars:

   ```bash
   gcloud builds submit --project YOUR_PROJECT --tag europe-west1-docker.pkg.dev/YOUR_PROJECT/undertow/server:v1
   ```

4. Create everything else:

   ```bash
   terraform -chdir=infra apply
   ```

5. The site is private. Open it as yourself through a local proxy:

   ```bash
   gcloud run services proxy undertow --project YOUR_PROJECT --region europe-west1 --port 8090
   ```

To remove it all, **including every uploaded track**, lift the data protection and then destroy:

```bash
terraform -chdir=infra apply -var protect_data=false
```

```bash
terraform -chdir=infra destroy -var protect_data=false
```

## Layout

| Path | Role |
| --- | --- |
| `internal/api` | HTTP API and media origin |
| `internal/worker` | Transcode jobs: leases, retries, publishing |
| `internal/media` | ffmpeg: probe, loudness, waveform, HLS |
| `internal/store` | SQLite or Postgres: tracks, job queue, plays, comments |
| `internal/signing` | Expiring media URLs |
| `internal/blob` | Local disk or Cloud Storage behind one interface |
| `web` | Front end, no build step, embedded in the binary |
| `infra` | Terraform for Google Cloud |

Why it is built this way: [DESIGN.md](DESIGN.md).
