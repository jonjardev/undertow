# Design

## The path of a track

```
upload ──► source file + (track row, job row)      202 Accepted
                        │
                   worker leases job
                        │
        probe ► loudness + waveform ► 3 bitrates of HLS
                        │
             upload files, then flip track to "ready"

play ──► POST /streams ──► signed URL ──► playlists and segments (no database)
```

## Streaming

**HLS with fMP4 (CMAF) segments, not a plain MP3 file.** A single file cannot change bitrate when the network does. HLS plays on iOS and, through Media Source Extensions, everywhere else. fMP4 segments, unlike MPEG-TS, can also be listed in a DASH manifest, so adding DASH would not mean storing the audio twice.

**AAC at 64, 128 and 256 kbps.** AAC-LC is the codec every HLS client decodes. Opus sounds better at 64 kbps and would be the first addition. All three come from one ffmpeg run, so their segments cut at identical times. A test checks this, because misaligned cuts cause audible glitches on a switch.

**6-second segments.** Shorter ones start faster; longer ones mean fewer requests and better CDN efficiency. Six is Apple's recommendation.

**Start low, then climb.** hls.js by default downloads a segment to measure speed, then discards it. On a link throttled to 170 kbps that meant 7.6 s to first sound. Playing the lowest bitrate at once brought it to 2.6 s (one run each). The cost is up to about two segments of lower quality on the first track; later tracks start from the measured speed.

**A 30-second buffer cap.** People skip. Everything buffered beyond the skip is bandwidth paid for and thrown away.

## Signed URLs

Media links expire and are signed with HMAC-SHA256. The signature sits in the **path**, `/media/{expiry}/{signature}/{track}/{version}/…`, because relative URLs in a playlist inherit the path but not the query string. One signature covers the playlist and all segments, and no playlist is rewritten per listener.

- Verification needs only the key, never the database, so a CDN edge can do it.
- Expiry is rounded to a window, so replays reuse the same URL and the browser cache.
- The player swaps in a fresh signature before the old one expires. If a laptop slept through that, it recovers from the 403.

This is access control, not DRM: someone with a valid link can save the audio.

## Processing uploads

**The queue is a database table.** The track and its job are written in one transaction, so a crash cannot leave a track with no job. With a separate broker that needs an outbox. The limit is throughput: at high volume, move to SQS or Kafka and keep the outbox.

**Leases with fencing tokens.** A worker holds a job for 60 s and keeps renewing. If it dies, another takes over. If it was only paused and wakes up late, its token no longer matches and it cannot publish over the newer result.

**Publishing is one database update.** Files go up under a new version ID first; the track then points at that version. Listeners never see half a transcode, and files never change, so they can be cached for ever.

**Bad files fail at once, bad luck is retried.** An unreadable file is rejected with a message for the uploader. Other errors retry with backoff, four attempts in all.

**Uploads are treated as hostile.** ffmpeg can read playlist formats that point to other files or URLs, so a fake "song" could make the server fetch internal addresses. Input formats and protocols are allow-listed, and tests upload such files.

## Audio

**Loudness is measured, not baked in.** Each track is measured to EBU R128 and the player turns loud ones down to -14 LUFS. The artist's master is untouched and the target can change without re-encoding. Quiet tracks are not boosted, since that could clip. iOS ignores volume set by a page, so there it has no effect.

**Waveforms are computed once, on the server,** in the same decode as loudness: 400 values per track, streamed so memory stays flat for long files.

## API and data

- `202 Accepted` for uploads, since the work happens later.
- One error shape everywhere: a stable `code` for clients, a `message` for people.
- UUIDv7 IDs sort by time, so the primary key is also the feed order and page cursor.
- Plays are counted by the server: once per stream, and only after 30 s (or half of a short track) could have elapsed. Client retries are harmless.
- SQLite on a laptop, so a reviewer needs one command; Postgres in the cloud, so instances can share it. One schema and one set of queries serve both, and the same tests run on each. The one real difference is claiming a job, where Postgres needs `FOR UPDATE SKIP LOCKED`.

## On Google Cloud

**Cloud Run, Cloud Storage and Cloud SQL.** No servers to patch, and the app costs nothing while idle. The database is the exception: it is always on.

**One service for both API and transcoding.** Simple, with a catch: at zero instances, a job interrupted mid-way waits until the next visitor. `min_instances = 1` avoids that at a price. The fuller answer is a Cloud Run job per upload.

**CPU stays on between requests,** because transcoding runs after the upload has been answered.

**HTTP/2 to the container.** Cloud Run limits HTTP/1 requests to 32 MiB, less than one lossless song.

**200 MB uploads and 2 GiB of memory.** Temporary files on Cloud Run live in memory, so the source and all output must fit in it.

**Private by default.** The app has no logins, so Terraform refuses to grant access to everyone. The bucket cannot be made public, the database accepts only authenticated Cloud SQL connections, and the app's identity can reach only its own bucket and secrets. Its database role is project-wide, because Google offers nothing narrower without IAM conditions.

**Secrets stay out of Terraform state.** They are generated as ephemeral values and passed as write-only arguments.

## Operating it

`/metrics` exposes queue depth, transcode results and time, bytes served and refused links, plus two figures only the player knows: time to first sound and stalls. Those last two are what I would alert on, since they are what listeners feel. SIGTERM returns running jobs to the queue immediately.

## Front end

Plain JavaScript with no build step, because this is a backend piece. `player.js` owns playback and knows nothing about the page. The waveform is both the seek bar and the cover art. "Stream details" makes the backend's work visible.

## Left out

- **Accounts.** Anyone can upload and comment, so this must not face the internet as it is. Rate limits belong with this.
- **A CDN.** The media path is shaped for one, but for now Cloud Run serves every segment.
- **Continuous deployment** and remote Terraform state.
- **Copyright detection and moderation,** which a real upload platform cannot skip.
- **Clean-up** of files left by failed attempts, and of old stream rows.

## At SoundCloud's scale

1. Split the binary: API, media origin and workers scale on different signals (requests, bytes, queue depth).
2. Put a CDN in front of the origin, verifying the signature at the edge and leaving it out of the cache key.
3. Transcode by demand. Most of a huge catalogue is rarely played, so store one rendition up front and make the rest on first play.
4. Count plays through an event stream. Updating one row per play turns a hit song into a lock queue.
