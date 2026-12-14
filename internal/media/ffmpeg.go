package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/isnotnick/gogallery/internal/config"
	"github.com/isnotnick/gogallery/internal/store"
)

// FFmpeg runs the ffmpeg and ffprobe command-line tools.
type FFmpeg struct {
	ffmpeg    string
	ffprobe   string
	transcode config.Transcode
}

// NewFFmpeg locates the binaries. It returns nil if ffmpeg can't be found, in
// which case videos are still listed and played directly, but without
// thumbnails, timeline previews or transcoding.
func NewFFmpeg(cfg config.Config) (*FFmpeg, error) {
	exeDir := ""
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	}
	ff, err := findTool(cfg.FFmpeg, exeDir)
	if err != nil {
		return nil, fmt.Errorf("ffmpeg not found (%q): %w", cfg.FFmpeg, err)
	}
	probe, err := findTool(cfg.FFprobe, exeDir)
	if err != nil {
		// Fall back to an ffprobe next to the ffmpeg binary.
		var err2 error
		if probe, err2 = findTool(filepath.Join(filepath.Dir(ff), "ffprobe"+filepath.Ext(ff)), ""); err2 != nil {
			return nil, fmt.Errorf("ffprobe not found (%q): %w", cfg.FFprobe, err)
		}
	}
	return &FFmpeg{ffmpeg: ff, ffprobe: probe, transcode: cfg.Transcode}, nil
}

// Paths returns the ffmpeg and ffprobe binaries in use.
func (f *FFmpeg) Paths() (ffmpeg, ffprobe string) { return f.ffmpeg, f.ffprobe }

// findTool resolves a configured program name to an absolute path. A path
// (absolute or relative) is used as given. A bare name is looked for next to
// the gogallery executable (exeDir), then on the PATH, then in the current
// directory. Go's exec.LookPath refuses a program found only in the current
// directory (exec.ErrDot), although Windows itself would run it there; here it
// is accepted, because that is where people put ffmpeg.exe.
func findTool(name, exeDir string) (string, error) {
	if filepath.Base(name) != name {
		p, err := exec.LookPath(name)
		if err != nil && !errors.Is(err, exec.ErrDot) {
			return "", err
		}
		return filepath.Abs(p)
	}
	if exeDir != "" {
		if p, err := exec.LookPath(filepath.Join(exeDir, name)); err == nil {
			return filepath.Abs(p)
		}
	}
	p, err := exec.LookPath(name)
	if errors.Is(err, exec.ErrDot) {
		err = nil
	}
	if err != nil {
		return "", err
	}
	return filepath.Abs(p)
}

type probeOutput struct {
	Streams []struct {
		CodecType   string `json:"codec_type"`
		CodecName   string `json:"codec_name"`
		Width       int    `json:"width"`
		Height      int    `json:"height"`
		PixFmt      string `json:"pix_fmt"`
		Duration    string `json:"duration"`
		Disposition struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
		SideData []struct {
			Rotation float64 `json:"rotation"`
		} `json:"side_data_list"`
		Tags map[string]string `json:"tags"`
	} `json:"streams"`
	Format struct {
		FormatName string `json:"format_name"`
		Duration   string `json:"duration"`
	} `json:"format"`
}

// Probe reads technical details of a media file.
func (f *FFmpeg) Probe(ctx context.Context, file string) (store.ProbeResult, error) {
	cmd := exec.CommandContext(ctx, f.ffprobe, "-v", "error", "-print_format", "json",
		"-show_format", "-show_streams", file)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return store.ProbeResult{}, fmt.Errorf("ffprobe: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	var p probeOutput
	if err := json.Unmarshal(out, &p); err != nil {
		return store.ProbeResult{}, fmt.Errorf("ffprobe output: %w", err)
	}
	var r store.ProbeResult
	r.Format = p.Format.FormatName
	r.Duration, _ = strconv.ParseFloat(p.Format.Duration, 64)
	for _, s := range p.Streams {
		switch s.CodecType {
		case "video":
			if r.VCodec != "" || s.Disposition.AttachedPic == 1 {
				continue
			}
			r.VCodec, r.Width, r.Height, r.PixFmt = s.CodecName, s.Width, s.Height, s.PixFmt
			rot := 0.0
			for _, sd := range s.SideData {
				if sd.Rotation != 0 {
					rot = sd.Rotation
				}
			}
			if v, ok := s.Tags["rotate"]; ok {
				rot, _ = strconv.ParseFloat(v, 64)
			}
			if int(rot)%180 != 0 {
				r.Width, r.Height = r.Height, r.Width
			}
			if r.Duration == 0 {
				r.Duration, _ = strconv.ParseFloat(s.Duration, 64)
			}
		case "audio":
			if r.ACodec == "" {
				r.ACodec = s.CodecName
			}
		}
	}
	return r, nil
}

// run executes ffmpeg and returns stdout.
func (f *FFmpeg) run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, f.ffmpeg, append([]string{"-hide_banner", "-loglevel", "error", "-nostdin"}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg: %w: %s", err, lastLine(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

func secs(t float64) string { return strconv.FormatFloat(t, 'f', 3, 64) }

func scaleBox(w, h int) string {
	return fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease", w, h)
}

// VideoThumbnail grabs a representative frame about 10% of the way in.
func (f *FFmpeg) VideoThumbnail(ctx context.Context, file string, duration float64, size int) ([]byte, error) {
	at := 0.0
	if duration > 2 {
		at = duration * 0.1
	}
	grab := func(at float64, filter string) ([]byte, error) {
		return f.run(ctx, "-ss", secs(at), "-i", file, "-map", "0:v:0", "-an", "-sn", "-dn",
			"-vf", filter, "-frames:v", "1", "-f", "image2pipe", "-c:v", "mjpeg", "-q:v", "4", "pipe:1")
	}
	// The thumbnail filter picks the most representative frame of a short run,
	// which avoids black frames from fades.
	b, err := grab(at, "thumbnail=30,"+scaleBox(size, size))
	if err == nil && len(b) == 0 && at > 0 {
		b, err = grab(0, scaleBox(size, size))
	}
	if err == nil && len(b) == 0 {
		err = errors.New("ffmpeg produced no frame")
	}
	return b, err
}

// Frame grabs a small frame near time t, fast enough to be done on demand.
// It seeks to the nearest keyframe at or before t and only decodes keyframes.
func (f *FFmpeg) Frame(ctx context.Context, file string, t float64, width int) ([]byte, error) {
	args := []string{"-noaccurate_seek", "-ss", secs(t), "-i", file, "-map", "0:v:0", "-an", "-sn", "-dn",
		"-vf", fmt.Sprintf("scale=%d:-2", width), "-frames:v", "1",
		"-f", "image2pipe", "-c:v", "mjpeg", "-q:v", "6", "pipe:1"}
	b, err := f.run(ctx, append([]string{"-skip_frame", "nokey"}, args...)...)
	if err == nil && len(b) == 0 {
		// Keyframe-only decoding sometimes yields nothing near the end of a
		// file; decoding every frame from the same point works.
		b, err = f.run(ctx, args...)
	}
	if err == nil && len(b) == 0 {
		err = errors.New("ffmpeg produced no frame")
	}
	return b, err
}

// ImageThumbnail uses ffmpeg to thumbnail an image Go can't decode natively.
func (f *FFmpeg) ImageThumbnail(ctx context.Context, file string, size int) ([]byte, error) {
	b, err := f.run(ctx, "-i", file, "-vf", scaleBox(size, size), "-frames:v", "1",
		"-f", "image2pipe", "-c:v", "mjpeg", "-q:v", "4", "pipe:1")
	if err == nil && len(b) == 0 {
		err = errors.New("ffmpeg produced no frame")
	}
	return b, err
}

// CopiesVideo reports whether streaming m can pass its video through untouched
// (H.264 that browsers can decode and that needs no scaling) instead of re-encoding.
func (f *FFmpeg) CopiesVideo(m store.Media) bool {
	return m.VCodec == "h264" && (m.PixFmt == "yuv420p" || m.PixFmt == "yuvj420p") &&
		(f.transcode.MaxHeight == 0 || m.Height <= f.transcode.MaxHeight)
}

// KeyframeBefore returns the time of the last video keyframe at or before t.
// A stream that copies video can only start on a keyframe, so the player needs
// to know where it really starts.
func (f *FFmpeg) KeyframeBefore(ctx context.Context, file string, t float64) (float64, error) {
	cmd := exec.CommandContext(ctx, f.ffprobe, "-v", "error", "-select_streams", "v:0", "-skip_frame", "nokey",
		"-read_intervals", secs(t)+"%+#1", "-show_entries", "frame=pts_time,pkt_dts_time", "-of", "csv=p=0", file)
	out, err := cmd.Output()
	if err != nil {
		return t, fmt.Errorf("ffprobe keyframe: %w", err)
	}
	for _, field := range strings.FieldsFunc(string(out), func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
		if v, err := strconv.ParseFloat(strings.TrimSpace(field), 64); err == nil && v <= t+0.001 {
			return v, nil
		}
	}
	return t, errors.New("ffprobe found no keyframe")
}

// TranscodeArgs builds the ffmpeg arguments that turn m into a fragmented MP4
// stream starting at start seconds. H.264 video and AAC audio are copied
// rather than re-encoded where possible.
func (f *FFmpeg) TranscodeArgs(file string, m store.Media, start float64) []string {
	tc := f.transcode
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin"}
	copyVideo := f.CopiesVideo(m)
	if start > 0 {
		ss := start
		if copyVideo {
			// start is a keyframe time (see KeyframeBefore). ffmpeg seeks about
			// 0.13s early on video with B-frames, which would land on the
			// previous keyframe, so aim just past it.
			ss += 0.15
		}
		args = append(args, "-ss", secs(ss))
	}
	args = append(args, "-i", file, "-map", "0:v:0", "-map", "0:a:0?", "-sn", "-dn")

	if copyVideo {
		args = append(args, "-c:v", "copy")
	} else {
		filter := "scale=trunc(iw/2)*2:trunc(ih/2)*2"
		if tc.MaxHeight > 0 {
			filter = fmt.Sprintf("scale=-2:'min(%d,trunc(ih/2)*2)'", tc.MaxHeight)
		}
		args = append(args, "-vf", filter, "-c:v", tc.Encoder, "-pix_fmt", "yuv420p")
		if tc.Encoder == "libx264" {
			args = append(args, "-preset", tc.Preset, "-crf", strconv.Itoa(tc.CRF),
				"-profile:v", "high")
		} else if tc.Bitrate != "" {
			args = append(args, "-b:v", tc.Bitrate)
		}
		args = append(args, "-g", "48", "-keyint_min", "48")
	}
	if m.ACodec == "aac" {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, "-c:a", "aac", "-ac", "2", "-b:a", tc.AudioBitrate)
	}
	return append(args, "-avoid_negative_ts", "make_zero",
		"-movflags", "frag_keyframe+empty_moov+default_base_moof", "-frag_duration", "2000000",
		"-f", "mp4", "pipe:1")
}

// Transcode streams m as fragmented MP4 to w until it finishes or ctx is cancelled.
func (f *FFmpeg) Transcode(ctx context.Context, file string, m store.Media, start float64, w io.Writer) error {
	cmd := exec.CommandContext(ctx, f.ffmpeg, f.TranscodeArgs(file, m, start)...)
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = w, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil // client went away
		}
		return fmt.Errorf("transcode: %w: %s", err, lastLine(stderr.String()))
	}
	return nil
}
