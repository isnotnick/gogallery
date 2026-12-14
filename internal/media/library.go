// Package media scans the media directory, generates thumbnails and timeline
// previews, and decides how each video is streamed.
package media

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/isnotnick/gogallery/internal/config"
	"github.com/isnotnick/gogallery/internal/store"
)

var imageExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".bmp": true, ".avif": true,
}

var videoExts = map[string]bool{
	".mp4": true, ".m4v": true, ".mov": true, ".mkv": true, ".webm": true, ".avi": true, ".wmv": true,
	".flv": true, ".mpg": true, ".mpeg": true, ".ts": true, ".m2ts": true, ".mts": true, ".3gp": true,
	".ogv": true, ".vob": true, ".divx": true, ".asf": true,
}

// Folders that NAS boxes and operating systems litter around.
var skipDirs = map[string]bool{
	"@eaDir": true, "#recycle": true, "$RECYCLE.BIN": true, "System Volume Information": true, "lost+found": true,
}

// KindOf returns the media kind for a file name, or "" if it isn't media.
func KindOf(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch {
	case imageExts[ext]:
		return store.KindImage
	case videoExts[ext]:
		return store.KindVideo
	}
	return ""
}

// ErrNoThumbnail means no thumbnail could be made for an item.
var ErrNoThumbnail = errors.New("no thumbnail available")

// Status describes what the library is doing.
type Status struct {
	Scanning bool
	Pending  int
	Images   int
	Videos   int
	LastScan time.Time
	FFmpeg   bool
}

// Library ties the media directory, the database and ffmpeg together.
type Library struct {
	root string
	cfg  config.Config
	st   *store.Store
	ff   *FFmpeg // nil when ffmpeg is unavailable

	ctx context.Context // lifetime of the library, for work that outlives a request

	bg, fg chan struct{} // limits concurrent heavy jobs: background and interactive
	sf     singleflight.Group

	rescan chan struct{}
	warm   chan int64

	scanning atomic.Bool
	pending  atomic.Int64
	lastScan atomic.Int64
	scanMu   sync.Mutex
}

// New creates a library. ff may be nil.
func New(ctx context.Context, cfg config.Config, st *store.Store, ff *FFmpeg) (*Library, error) {
	root, err := filepath.Abs(cfg.MediaDir)
	if err != nil {
		return nil, err
	}
	l := &Library{
		root:   root,
		cfg:    cfg,
		st:     st,
		ff:     ff,
		ctx:    ctx,
		bg:     make(chan struct{}, cfg.Workers),
		fg:     make(chan struct{}, max(2, cfg.Workers)),
		rescan: make(chan struct{}, 1),
		warm:   make(chan int64, 4),
	}
	l.pending.Store(int64(st.PendingCount(ctx)))
	return l, nil
}

// Root returns the absolute media directory.
func (l *Library) Root() string { return l.root }

// HasFFmpeg reports whether ffmpeg is available.
func (l *Library) HasFFmpeg() bool { return l.ff != nil }

// FFmpeg returns the ffmpeg runner, or nil.
func (l *Library) FFmpeg() *FFmpeg { return l.ff }

// FilePath returns the absolute path of an item on disk.
func (l *Library) FilePath(m store.Media) string {
	return filepath.Join(l.root, filepath.FromSlash(m.Path))
}

// Status reports progress.
func (l *Library) Status(ctx context.Context) Status {
	s := Status{Scanning: l.scanning.Load(), Pending: int(l.pending.Load()), FFmpeg: l.ff != nil}
	s.Images, s.Videos = l.st.Counts(ctx)
	if t := l.lastScan.Load(); t > 0 {
		s.LastScan = time.Unix(t, 0)
	}
	return s
}

// Rescan asks the background loop to rescan soon.
func (l *Library) Rescan() {
	select {
	case l.rescan <- struct{}{}:
	default:
	}
}

// Run scans and processes the library until ctx is cancelled.
func (l *Library) Run(ctx context.Context) {
	go l.previewWarmer(ctx)
	for {
		if err := l.Scan(ctx); err != nil && ctx.Err() == nil {
			log.Printf("scan: %v", err)
		}
		l.Process(ctx)
		var tick <-chan time.Time
		var timer *time.Timer
		if d := l.cfg.ScanInterval.Duration; d > 0 {
			timer = time.NewTimer(d)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-l.rescan:
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// Scan walks the media directory and updates the index.
func (l *Library) Scan(ctx context.Context) error {
	l.scanMu.Lock()
	defer l.scanMu.Unlock()
	l.scanning.Store(true)
	defer l.scanning.Store(false)
	start := time.Now()

	var found []store.FoundFile
	err := filepath.WalkDir(l.root, func(p string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			if p == l.root {
				return err // never treat an unreadable root as "everything was deleted"
			}
			log.Printf("scan: %v", err)
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if p == l.root {
			return nil
		}
		name := d.Name()
		if (!l.cfg.ShowHidden && strings.HasPrefix(name, ".")) || (d.IsDir() && skipDirs[name]) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		kind := KindOf(name)
		if kind == "" {
			return nil
		}
		var info fs.FileInfo
		if d.Type()&fs.ModeSymlink != 0 {
			info, err = os.Stat(p)
		} else {
			info, err = d.Info()
		}
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(l.root, p)
		if err != nil {
			return nil
		}
		found = append(found, store.FoundFile{
			Path: filepath.ToSlash(rel), Kind: kind, Size: info.Size(), MTime: info.ModTime().Unix(),
		})
		return nil
	})
	if err != nil {
		return err
	}
	added, updated, removed, err := l.st.ApplyScan(ctx, found)
	if err != nil {
		return err
	}
	l.lastScan.Store(time.Now().Unix())
	l.pending.Store(int64(l.st.PendingCount(ctx)))
	if added+updated+removed > 0 {
		log.Printf("scan: %d files (%d new, %d changed, %d removed) in %s",
			len(found), added, updated, removed, time.Since(start).Round(time.Millisecond))
	}
	return nil
}

// RetryFailed marks items whose thumbnail failed as pending again, so a newly
// installed ffmpeg gets a chance at them.
func (l *Library) RetryFailed(ctx context.Context) error {
	return l.st.ResetFailed(ctx, l.ff != nil)
}

// Process generates missing probe data and thumbnails in the background.
func (l *Library) Process(ctx context.Context) {
	for ctx.Err() == nil {
		batch, err := l.st.Pending(ctx, 100)
		if err != nil {
			log.Printf("process: %v", err)
			return
		}
		if len(batch) == 0 {
			l.pending.Store(0)
			return
		}
		var wg sync.WaitGroup
		var progressed atomic.Int64
		jobs := make(chan store.Media)
		for range l.cfg.Workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for m := range jobs {
					if l.processOne(ctx, m) {
						progressed.Add(1)
					}
				}
			}()
		}
		for _, m := range batch {
			jobs <- m
		}
		close(jobs)
		wg.Wait()
		l.pending.Store(int64(l.st.PendingCount(ctx)))
		if progressed.Load() == 0 {
			return // the database refused every update; try again next scan
		}
	}
}

// processOne probes and thumbnails one item, reporting whether its state was saved.
func (l *Library) processOne(ctx context.Context, m store.Media) bool {
	if m.Kind == store.KindVideo && !m.Probed {
		var err error
		if m, err = l.probe(ctx, m); err != nil {
			return false
		}
	}
	if m.ThumbStatus == store.ThumbPending {
		_, err := l.generateThumb(ctx, m, l.bg)
		if err != nil && !errors.Is(err, ErrNoThumbnail) {
			return false
		}
	}
	return true
}

func acquire(ctx context.Context, sem chan struct{}) error {
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// probe reads video details with ffprobe and saves them. Failures are saved
// too, so the file isn't probed again until it changes.
func (l *Library) probe(ctx context.Context, m store.Media) (store.Media, error) {
	var res store.ProbeResult
	if l.ff != nil {
		pctx, cancel := context.WithTimeout(ctx, time.Minute)
		r, err := l.ff.Probe(pctx, l.FilePath(m))
		cancel()
		if ctx.Err() != nil {
			return m, ctx.Err()
		}
		if err != nil {
			log.Printf("probe %s: %v", m.Path, err)
		} else {
			res = r
		}
	}
	if err := l.st.SetProbe(ctx, m.ID, res); err != nil {
		return m, err
	}
	m.Probed = true
	m.Duration, m.Width, m.Height = res.Duration, res.Width, res.Height
	m.VCodec, m.ACodec, m.PixFmt, m.Format = res.VCodec, res.ACodec, res.PixFmt, res.Format
	return m, nil
}

// generateThumb makes and stores a thumbnail, sharing the work with any
// concurrent request for the same item.
func (l *Library) generateThumb(ctx context.Context, m store.Media, sem chan struct{}) ([]byte, error) {
	v, err, _ := l.sf.Do(fmt.Sprintf("thumb:%d", m.ID), func() (any, error) {
		// Another caller may have just finished it.
		if b, err := l.st.Thumb(ctx, m.ID); err == nil {
			return b, nil
		}
		if err := acquire(ctx, sem); err != nil {
			return nil, err
		}
		defer func() { <-sem }()

		file := l.FilePath(m)
		var data []byte
		var err error
		switch m.Kind {
		case store.KindImage:
			var w, h int
			data, w, h, err = imageThumbnail(file, l.cfg.ThumbSize)
			if err == nil {
				err = l.st.SetProbe(ctx, m.ID, store.ProbeResult{Width: w, Height: h})
			} else if l.ff != nil {
				tctx, cancel := context.WithTimeout(ctx, time.Minute)
				data, err = l.ff.ImageThumbnail(tctx, file, l.cfg.ThumbSize)
				cancel()
			}
		case store.KindVideo:
			if l.ff == nil {
				err = errors.New("ffmpeg is not available")
				break
			}
			tctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			data, err = l.ff.VideoThumbnail(tctx, file, m.Duration, l.cfg.ThumbSize)
			cancel()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			if l.ff != nil || m.Kind == store.KindImage {
				log.Printf("thumbnail %s: %v", m.Path, err)
			}
			if err := l.st.SetThumb(ctx, m.ID, nil); err != nil {
				return nil, err
			}
			return nil, ErrNoThumbnail
		}
		if err := l.st.SetThumb(ctx, m.ID, data); err != nil {
			return nil, err
		}
		return data, nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]byte), nil
}

// Thumbnail returns an item's thumbnail, generating it now if needed.
func (l *Library) Thumbnail(ctx context.Context, id int64) ([]byte, error) {
	if b, err := l.st.Thumb(ctx, id); err == nil {
		return b, nil
	}
	m, err := l.st.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if m.ThumbStatus == store.ThumbFailed {
		return nil, ErrNoThumbnail
	}
	// Work on behalf of the request carries on if the browser gives up, so the
	// result is there next time; it is bounded by the library's lifetime.
	if m, err = l.EnsureProbed(ctx, m); err != nil {
		return nil, err
	}
	return l.generateThumb(l.ctx, m, l.fg)
}

// EnsureProbed probes a video now if the background worker hasn't yet.
func (l *Library) EnsureProbed(ctx context.Context, m store.Media) (store.Media, error) {
	if m.Probed || m.Kind != store.KindVideo {
		return m, nil
	}
	v, err, _ := l.sf.Do(fmt.Sprintf("probe:%d", m.ID), func() (any, error) {
		return l.probe(l.ctx, m)
	})
	if err != nil {
		return m, err
	}
	return v.(store.Media), nil
}

// PreviewCount is how many timeline preview frames a video has (0 for none).
func (l *Library) PreviewCount(m store.Media) int {
	if l.ff == nil || m.Kind != store.KindVideo || m.Duration <= 0 || l.cfg.PreviewFrames == 0 {
		return 0
	}
	n := l.cfg.PreviewFrames
	if float64(n) > m.Duration {
		n = int(math.Ceil(m.Duration))
	}
	return n
}

// PreviewTime is the time in seconds that preview frame idx shows.
func PreviewTime(m store.Media, idx, n int) float64 {
	return (float64(idx) + 0.5) * m.Duration / float64(n)
}

// Preview returns timeline frame idx of a video, generating it if needed.
func (l *Library) Preview(ctx context.Context, m store.Media, idx int) ([]byte, error) {
	n := l.PreviewCount(m)
	if idx < 0 || idx >= n {
		return nil, store.ErrNotFound
	}
	if b, err := l.st.Preview(ctx, m.ID, idx, n); err == nil {
		return b, nil
	}
	v, err, _ := l.sf.Do(fmt.Sprintf("preview:%d:%d:%d", m.ID, idx, n), func() (any, error) {
		if b, err := l.st.Preview(l.ctx, m.ID, idx, n); err == nil {
			return b, nil
		}
		if err := acquire(l.ctx, l.fg); err != nil {
			return nil, err
		}
		defer func() { <-l.fg }()
		fctx, cancel := context.WithTimeout(l.ctx, 30*time.Second)
		defer cancel()
		b, err := l.ff.Frame(fctx, l.FilePath(m), PreviewTime(m, idx, n), l.cfg.PreviewWidth)
		if err != nil {
			return nil, err
		}
		if err := l.st.PutPreview(l.ctx, m.ID, idx, n, b); err != nil {
			return nil, err
		}
		return b, nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]byte), nil
}

// WarmPreviews asks for all of a video's timeline frames to be generated in
// the background, so scrubbing is instant once someone starts watching.
func (l *Library) WarmPreviews(id int64) {
	select {
	case l.warm <- id:
	default:
	}
}

func (l *Library) previewWarmer(ctx context.Context) {
	for {
		var id int64
		select {
		case <-ctx.Done():
			return
		case id = <-l.warm:
		}
		m, err := l.st.Get(ctx, id)
		if err != nil {
			continue
		}
		n := l.PreviewCount(m)
		if n == 0 {
			continue
		}
		have, err := l.st.PreviewIndexes(ctx, id, n)
		if err != nil {
			continue
		}
		for _, idx := range refineOrder(n) {
			if have[idx] {
				continue
			}
			if ctx.Err() != nil || len(l.warm) > 0 {
				break // someone opened another video: switch to it
			}
			if _, err := l.Preview(ctx, m, idx); err != nil {
				log.Printf("preview %s #%d: %v", m.Path, idx, err)
				break
			}
		}
	}
}

// refineOrder lists 0..n-1 coarse-to-fine (0, n/2, n/4, 3n/4, ...), so that a
// partly generated timeline still covers the whole video evenly.
func refineOrder(n int) []int {
	step := 1
	for step < n {
		step *= 2
	}
	seen := make([]bool, n)
	out := make([]int, 0, n)
	for ; step >= 1; step /= 2 {
		for i := 0; i < n; i += step {
			if !seen[i] {
				seen[i] = true
				out = append(out, i)
			}
		}
	}
	return out
}

// PlayMode says how a video should be delivered to the browser: "direct"
// serves the file as-is, "transcode" streams it through ffmpeg.
func (l *Library) PlayMode(m store.Media) string {
	if l.ff == nil || NativePlayable(m) {
		return "direct"
	}
	return "transcode"
}

// NativePlayable reports whether mainstream browsers can play the file as-is.
func NativePlayable(m store.Media) bool {
	ext := strings.ToLower(filepath.Ext(m.Name))
	if m.VCodec == "" {
		// Unknown codecs: try the browser first; the player falls back to transcoding.
		return ext == ".mp4" || ext == ".m4v" || ext == ".webm" || ext == ".mov"
	}
	switch ext {
	case ".mp4", ".m4v", ".mov":
		v := (m.VCodec == "h264" && (m.PixFmt == "yuv420p" || m.PixFmt == "yuvj420p")) ||
			m.VCodec == "av1" || m.VCodec == "vp9"
		a := m.ACodec == "" || m.ACodec == "aac" || m.ACodec == "mp3" || m.ACodec == "opus" || m.ACodec == "flac"
		return v && a
	case ".webm":
		v := m.VCodec == "vp8" || m.VCodec == "vp9" || m.VCodec == "av1"
		a := m.ACodec == "" || m.ACodec == "opus" || m.ACodec == "vorbis"
		return v && a
	}
	return false
}
