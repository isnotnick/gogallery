// Package config loads gogallery settings from a JSON file and command-line flags.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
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

// HTTPS configures the optional TLS listener. The certificate and key are PEM
// files maintained by something else (certbot, a reverse proxy's ACME client,
// a script); they are reloaded automatically when they change on disk.
type HTTPS struct {
	Enabled  bool   `json:"enabled"`
	Listen   string `json:"listen"`    // e.g. ":8443", or just "8443"
	CertFile string `json:"cert_file"` // PEM certificate, with any intermediates after it
	KeyFile  string `json:"key_file"`  // PEM private key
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
	HTTPS         HTTPS     `json:"https"`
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
		HTTPS:         HTTPS{Listen: ":8443"},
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
		listen     = fs.String("listen", def.Listen, "HTTP listen address or port (\"\" disables plain HTTP)")
		database   = fs.String("db", def.Database, "SQLite database file for thumbnails and metadata")
		password   = fs.String("password", "", "access password (or set GOGALLERY_PASSWORD)")
		title      = fs.String("title", def.Title, "site title")
		ffmpeg     = fs.String("ffmpeg", def.FFmpeg, "path to the ffmpeg binary")
		ffprobe    = fs.String("ffprobe", def.FFprobe, "path to the ffprobe binary")
		interval   = fs.Duration("scan-interval", def.ScanInterval.Duration, "how often to rescan the media directory (0 disables)")
		workers    = fs.Int("workers", def.Workers, "number of concurrent thumbnail/ffmpeg jobs")
		hidden     = fs.Bool("show-hidden", false, "include files and folders whose names start with a dot")
		version    = fs.Bool("version", false, "print the version and exit")
		https      = fs.Bool("https", false, "also serve HTTPS (needs -tls-cert and -tls-key)")
		httpsAddr  = fs.String("https-listen", def.HTTPS.Listen, "HTTPS listen address or port")
		tlsCert    = fs.String("tls-cert", "", "PEM certificate file for HTTPS (reloaded when it changes)")
		tlsKey     = fs.String("tls-key", "", "PEM private key file for HTTPS (reloaded when it changes)")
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
		case "https":
			cfg.HTTPS.Enabled = *https
		case "https-listen":
			cfg.HTTPS.Listen = *httpsAddr
		case "tls-cert":
			cfg.HTTPS.CertFile = *tlsCert
		case "tls-key":
			cfg.HTTPS.KeyFile = *tlsKey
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
	if err := c.validateListeners(); err != nil {
		return err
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

// validateListeners checks the HTTP and HTTPS addresses and the TLS files.
func (c *Config) validateListeners() error {
	c.Listen = normalizeAddr(c.Listen)
	c.HTTPS.Listen = normalizeAddr(c.HTTPS.Listen)
	if !c.HTTPS.Enabled {
		if c.Listen == "" {
			return errors.New("nothing to serve on: the HTTP listen address is empty and HTTPS is disabled")
		}
		return nil
	}
	if c.HTTPS.Listen == "" {
		return errors.New("https: a listen address or port is required")
	}
	if c.HTTPS.Listen == c.Listen {
		return fmt.Errorf("https: listen address %s is also used for HTTP", c.Listen)
	}
	if c.HTTPS.CertFile == "" || c.HTTPS.KeyFile == "" {
		return errors.New("https: both a certificate file (-tls-cert / cert_file) and a key file (-tls-key / key_file) are required")
	}
	for _, f := range []string{c.HTTPS.CertFile, c.HTTPS.KeyFile} {
		if _, err := os.Stat(f); err != nil {
			return fmt.Errorf("https: %w", err)
		}
	}
	return nil
}

// normalizeAddr turns a bare port such as "8443" into ":8443".
func normalizeAddr(a string) string {
	a = strings.TrimSpace(a)
	if a == "" {
		return ""
	}
	if _, err := strconv.Atoi(a); err == nil {
		return ":" + a
	}
	return a
}
