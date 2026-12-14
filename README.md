# GoGallery

A small, self-contained web gallery for the images and videos in a folder,
written in Go. It is aimed at simple home streaming: point it at a directory,
open a browser, sign in with a password, and browse and play.

- **Single binary** for Linux, macOS and Windows. Templates, CSS and JS are
  embedded, and SQLite is pure Go, so there's no CGO and nothing else to install
  apart from (optionally) ffmpeg.
- **Folder browsing** with thumbnails, folder covers, filters (images / videos),
  sorting, paging and filename search.
- **Video thumbnails** and **timeline previews**: hover over the seek bar to see
  a frame from that point. Preview frames are generated on demand, then filled in
  for the whole video in the background while you watch. They're cached in SQLite.
- **Streaming**: MP4/WebM files the browser can play are served as they are, with
  HTTP range support. Anything else (MKV, AVI, WMV, HEVC, 10-bit, AC-3 audio, ...)
  is transcoded on the fly by ffmpeg to fragmented MP4. H.264 video is copied
  rather than re-encoded where possible, so it uses almost no CPU. If the browser
  turns out not to be able to play an original file, the player switches to
  transcoding automatically.
- **Password login** with a session cookie (HttpOnly, SameSite=Lax), stored in
  SQLite so it survives restarts.
- Plain HTML and CSS. JavaScript is only used for the video player's controls and
  keyboard shortcuts.

## Requirements

- **ffmpeg and ffprobe** on the `PATH`, or set with `-ffmpeg` / `-ffprobe`. They're
  optional: without them images work fully and browser-compatible videos still
  play, but there are no video thumbnails, timeline previews or transcoding.
  - Debian/Ubuntu: `apt install ffmpeg`
  - macOS: `brew install ffmpeg`
  - Windows: `winget install ffmpeg`, or download a build and put `ffmpeg.exe` and
    `ffprobe.exe` next to `gogallery.exe` or on the `PATH`.

## Running

Download a build from the [Actions artifacts or Releases](../../releases), or build it
yourself (Go 1.26+):

```bash
go build -o gogallery .
```

Then:

```bash
./gogallery -media /path/to/media -password 'your password'
```

and open <http://localhost:8080>. If you don't give a password, a random one is
generated and printed in the log at startup. You can also set the password with
the `GOGALLERY_PASSWORD` environment variable.

### Flags

| Flag | Default | |
| --- | --- | --- |
| `-media DIR` (or a positional argument) | | Folder to search for images and videos (recursively) |
| `-config FILE` | | JSON config file (see below) |
| `-listen ADDR` | `:8080` | HTTP listen address or port (`""` turns plain HTTP off) |
| `-db FILE` | `gogallery.db` | SQLite database for the index, thumbnails, previews and sessions |
| `-password PW` | `$GOGALLERY_PASSWORD` | Access password |
| `-title NAME` | `GoGallery` | Site title |
| `-ffmpeg PATH`, `-ffprobe PATH` | `ffmpeg`, `ffprobe` | ffmpeg binaries |
| `-scan-interval D` | `10m` | How often to rescan for new, changed and deleted files (`0` disables; there's also a Rescan button) |
| `-workers N` | `2` | Concurrent thumbnail/ffmpeg jobs |
| `-show-hidden` | off | Include dot-files and dot-folders |
| `-https` | off | Also serve HTTPS (see [HTTPS](#https)) |
| `-https-listen ADDR` | `:8443` | HTTPS listen address or port |
| `-tls-cert FILE`, `-tls-key FILE` | | PEM certificate (with any intermediates) and private key for HTTPS |
| `-version` | | Print the version |

Flags override the config file.

### Config file

Everything can also go in a JSON file passed with `-config` (see
[`gogallery.example.json`](gogallery.example.json)):

```json
{
  "media_dir": "/srv/media",
  "listen": ":8080",
  "database": "/var/lib/gogallery/gogallery.db",
  "password": "change-me",
  "scan_interval": "10m",
  "workers": 2,
  "preview_frames": 100,
  "transcode": {
    "encoder": "libx264",
    "preset": "veryfast",
    "crf": 23,
    "max_height": 1080
  }
}
```

Other keys: `https` (see below), `title`, `ffmpeg`, `ffprobe`, `session_ttl` (e.g. `"720h"`),
`thumb_size` (px), `preview_width` (px), `show_hidden`, and in `transcode`:
`bitrate` (used for encoders other than libx264), `audio_bitrate`.

**Hardware encoding**: set `transcode.encoder` to `h264_nvenc` (NVIDIA),
`h264_qsv` (Intel), `h264_videotoolbox` (macOS) or `h264_vaapi`, if your ffmpeg
supports it. `max_height` scales down taller videos when they're re-encoded
(`0` keeps the original size).

### HTTPS

GoGallery can serve HTTPS itself, with a certificate and key you provide.
It's off by default. Turn it on in the config file:

```json
"https": {
  "enabled": true,
  "listen": ":8443",
  "cert_file": "/etc/letsencrypt/live/gallery.example.com/fullchain.pem",
  "key_file": "/etc/letsencrypt/live/gallery.example.com/privkey.pem"
}
```

or with flags:

```bash
./gogallery -media /srv/media -https -https-listen 8443 -tls-cert fullchain.pem -tls-key privkey.pem
```

- Plain HTTP keeps running on `listen` alongside it. Set `"listen": ""` (or
  `-listen ""`) to serve HTTPS only.
- The certificate file should hold the full chain (your certificate followed by
  any intermediates), as certbot's `fullchain.pem` does.
- Getting and renewing certificates is up to you (certbot, acme.sh, a script,
  ...). GoGallery checks the files every 30 seconds while it's in use and switches
  to a renewed certificate without a restart. If the new files don't load yet
  (for example the certificate has been replaced but not the key), it keeps
  using the old certificate until they do.
- The certificate is checked at startup, and its names and expiry date are
  logged.
- Session cookies set over HTTPS are marked `Secure`. TLS 1.2 or later is
  required, and HTTP/2 is used where the browser supports it.

## Supported files

- Images: JPEG, PNG, GIF, WebP, BMP, AVIF. EXIF orientation is honoured in
  thumbnails.
- Videos: MP4, M4V, MOV, MKV, WebM, AVI, WMV, FLV, MPEG, TS/M2TS/MTS, 3GP, OGV,
  VOB, DivX, ASF.

## Player keys

| Key | |
| --- | --- |
| Space / K | Play / pause |
| ← / → | Back / forward 5 s |
| J / L | Back / forward 10 s |
| ↑ / ↓ | Volume |
| 0–9 | Jump to 0%–90% |
| F | Full screen |
| M | Mute |
| Shift + ← / → | Previous / next item |
| Esc | Back to the folder |

In the image viewer, ← and → move between items.

## How it works

- A background loop walks the media folder at startup and every `scan_interval`.
  New and changed files are added to SQLite and deleted ones are removed. A worker
  pool then probes videos with ffprobe and makes thumbnails: Go's image decoders
  for images, and ffmpeg's `thumbnail` filter for videos (it avoids black frames).
  A thumbnail that hasn't been made yet when it's needed is made on demand.
- Timeline previews are single keyframes grabbed with
  `ffmpeg -skip_frame nokey -ss T`, which is fast enough to do while you hover.
  When a video page opens, the rest of its frames are generated in the
  background, coarse to fine, so the whole timeline fills in evenly.
- When transcoding, every seek starts a new ffmpeg process at the new position.
  The stream is fragmented MP4, so the browser starts playing at once. When the
  video stream is copied rather than re-encoded, the stream can only start on a
  keyframe, so a seek lands on the nearest keyframe before the point you chose.
  The server reports the exact start time, so the clock stays correct.

## Notes and limitations

- To use it over the internet, turn on [HTTPS](#https), or put it behind a
  reverse proxy that handles TLS (Caddy, nginx, Traefik). There is no automatic
  certificate issuing (ACME).
- Safari doesn't play live fragmented MP4 without range requests, so transcoded
  playback works best in Chrome, Edge and Firefox. Native MP4 files play
  everywhere.
- The database holds thumbnails and preview frames, roughly 20 KB per item plus
  about 0.5–1 MB per video whose timeline has been previewed. It's safe to delete
  the database: everything in it is rebuilt.

## Development

```bash
go test ./...
go run . -media /path/to/media -password test
```

The GitHub Actions workflow in `.github/workflows/build.yml` runs the tests and
builds release archives for:

- linux/amd64, linux/arm64, linux/armv7 and linux/386
- darwin/amd64 and darwin/arm64
- windows/amd64, windows/arm64 and windows/386

The archives are uploaded as workflow artifacts. Pushing a tag such as `v1.0.0`
also publishes them, with checksums, as a GitHub release.
