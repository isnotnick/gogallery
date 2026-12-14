// Package config loads gogallery settings from a JSON file and command-line flags.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"
)

// Duration is a time.Duration that reads from JSON as a string such as "10m".
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		v, err := time.ParseDuration(s)
		if err != nil {
			return err
		}
		d.Duration = v
		return nil
	}
	var n int64
	if err := json.Unmarshal(b, &n); err != nil {
		return fmt.Errorf("duration must be a string like \"10m\": %w", err)
	}
	d.Duration = time.Duration(n) * time.Second
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// Transcode holds ffmpeg settings used when a video can't be played natively by the browser.
type Transcode struct {
	Encoder      string `json:"encoder"`       // ffmpeg video encoder, e.g. libx264, h264_nvenc, h264_videotoolbox, h264_qsv
	Preset       string `json:"preset"`        // libx264 preset
	CRF          int    `json:"crf"`           // libx264 quality
	Bitrate      string `json:"bitrate"`       // used for non-libx264 encoders, e.g. "6M"
	AudioBitrate string `json:"audio_bitrate"` // e.g. "192k"
	MaxHeight    int    `json:"max_height"`    // scale down taller videos when transcoding; 0 = keep
}

// Config is the full application configuration.
type Config struct {
	MediaDir      string    `json:"media_dir"`
	Listen        string    `json:"listen"`
	Database      string    `json:"database"`
	Password      string    `json:"password"`
	Title         string    `json:"title"`
	FFmpeg        string    `json:"ffmpeg"`
	FFprobe       string    `json:"ffprobe"`
	ScanInterval  Duration  `json:"scan_interval"`
	SessionTTL    Duration  `json:"session_ttl"`
	Workers       int       `json:"workers"`
	ThumbSize     int       `json:"thumb_size"`
	PreviewFrames int       `json:"preview_frames"`
	PreviewWidth  int       `json:"preview_width"`
	ShowHidden    bool      `json:"show_hidden"`
	Transcode     Transcode `json:"transcode"`
}

// Default returns the built-in defaults.
func Default() Config {
	return Config{
		Listen:        ":8080",
		Database:      "gogallery.db",
		Title:         "GoGallery",
		FFmpeg:        "ffmpeg",
		FFprobe:       "ffprobe",
		ScanInterval:  Duration{10 * time.Minute},
		SessionTTL:    Duration{30 * 24 * time.Hour},
		Workers:       2,
		ThumbSize:     400,
		PreviewFrames: 100,
		PreviewWidth:  240,
		Transcode: Transcode{
			Encoder:      "libx264",
			Preset:       "veryfast",
			CRF:          23,
			Bitrate:      "6M",
			AudioBitrate: "192k",
			MaxHeight:    1080,
		},
	}
}

// Load reads the JSON file at path over the top of the defaults.
func Load(path string) (Config, error) {
	cfg := Default()
	if path == "" {
		return cfg, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}
	return cfg, nil
}

// FromArgs builds the configuration from the command line: defaults, then the
// -config file if given, then any flags that were set explicitly, then environment.
func FromArgs(name string, args []string) (Config, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	def := Default()
	var (
		configPath = fs.String("config", "", "path to a JSON config file")
		mediaDir   = fs.String("media", "", "directory to search for images and videos")
		listen     = fs.String("listen", def.Listen, "HTTP listen address")
		database   = fs.String("db", def.Database, "SQLite database file for thumbnails and metadata")
		password   = fs.String("password", "", "access password (or set GOGALLERY_PASSWORD)")
		title      = fs.String("title", def.Title, "site title")
		ffmpeg     = fs.String("ffmpeg", def.FFmpeg, "path to the ffmpeg binary")
		ffprobe    = fs.String("ffprobe", def.FFprobe, "path to the ffprobe binary")
		interval   = fs.Duration("scan-interval", def.ScanInterval.Duration, "how often to rescan the media directory (0 disables)")
		workers    = fs.Int("workers", def.Workers, "number of concurrent thumbnail/ffmpeg jobs")
		hidden     = fs.Bool("show-hidden", false, "include files and folders whose names start with a dot")
		version    = fs.Bool("version", false, "print the version and exit")
	)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: %s [flags] [media-dir]\n\nFlags:\n", name)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	if *version {
		return Config{}, ErrVersion
	}

	cfg, err := Load(*configPath)
	if err != nil {
		return cfg, err
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "media":
			cfg.MediaDir = *mediaDir
		case "listen":
			cfg.Listen = *listen
		case "db":
			cfg.Database = *database
		case "password":
			cfg.Password = *password
		case "title":
			cfg.Title = *title
		case "ffmpeg":
			cfg.FFmpeg = *ffmpeg
		case "ffprobe":
			cfg.FFprobe = *ffprobe
		case "scan-interval":
			cfg.ScanInterval = Duration{*interval}
		case "workers":
			cfg.Workers = *workers
		case "show-hidden":
			cfg.ShowHidden = *hidden
		}
	})
	if fs.NArg() > 1 {
		return cfg, errors.New("only one media directory may be given")
	}
	if fs.NArg() == 1 {
		cfg.MediaDir = fs.Arg(0)
	}
	if cfg.Password == "" {
		cfg.Password = os.Getenv("GOGALLERY_PASSWORD")
	}
	return cfg, cfg.Validate()
}

// ErrVersion is returned by FromArgs when -version was requested.
var ErrVersion = errors.New("version requested")

// Validate checks the configuration and fills in sane minimums.
func (c *Config) Validate() error {
	if c.MediaDir == "" {
		return errors.New("no media directory given: use -media DIR, a positional argument, or media_dir in the config file")
	}
	st, err := os.Stat(c.MediaDir)
	if err != nil {
		return fmt.Errorf("media directory: %w", err)
	}
	if !st.IsDir() {
		return fmt.Errorf("media directory %s is not a directory", c.MediaDir)
	}
	if c.Workers < 1 {
		c.Workers = 1
	}
	if c.ThumbSize < 64 {
		c.ThumbSize = 64
	}
	if c.PreviewFrames < 0 {
		c.PreviewFrames = 0
	}
	if c.PreviewWidth < 64 {
		c.PreviewWidth = 64
	}
	if c.SessionTTL.Duration <= 0 {
		c.SessionTTL = Duration{30 * 24 * time.Hour}
	}
	if c.Transcode.Encoder == "" {
		c.Transcode.Encoder = "libx264"
	}
	if c.Transcode.MaxHeight%2 == 1 {
		c.Transcode.MaxHeight++
	}
	return nil
}
