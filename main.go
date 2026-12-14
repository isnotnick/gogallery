// Command gogallery is a small, password-protected web gallery for the images
// and videos in a folder, with video thumbnails, timeline previews and
// on-the-fly transcoding through ffmpeg.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/isnotnick/gogallery/internal/config"
	"github.com/isnotnick/gogallery/internal/media"
	"github.com/isnotnick/gogallery/internal/server"
	"github.com/isnotnick/gogallery/internal/store"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	log.SetFlags(log.LstdFlags)
	cfg, err := config.FromArgs(os.Args[0], os.Args[1:])
	switch {
	case errors.Is(err, config.ErrVersion):
		fmt.Println("gogallery", version)
		return
	case errors.Is(err, flag.ErrHelp):
		return
	case err != nil:
		log.Fatal(err)
	}
	if err := run(cfg); err != nil {
		log.Fatal(err)
	}
}

func run(cfg config.Config) error {
	if cfg.Password == "" {
		b := make([]byte, 12)
		rand.Read(b)
		cfg.Password = base64.RawURLEncoding.EncodeToString(b)
		log.Printf("no password configured; using generated password: %s", cfg.Password)
		log.Printf("set one with -password, GOGALLERY_PASSWORD or the config file")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(cfg.Database)
	if err != nil {
		return err
	}
	defer st.Close()

	ff, err := media.NewFFmpeg(cfg)
	if err != nil {
		log.Printf("warning: %v", err)
		log.Printf("videos will play only if the browser supports them, without thumbnails or previews")
	} else {
		ffmpegPath, ffprobePath := ff.Paths()
		log.Printf("using %s and %s", ffmpegPath, ffprobePath)
	}
	lib, err := media.New(ctx, cfg, st, ff)
	if err != nil {
		return err
	}
	if err := lib.RetryFailed(ctx); err != nil {
		return err
	}
	srv, err := server.New(cfg, st, lib, version)
	if err != nil {
		return err
	}

	go lib.Run(ctx)
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				st.PurgeSessions(ctx)
			}
		}
	}()

	listeners, err := server.Listen(cfg)
	if err != nil {
		return err
	}
	log.Printf("gogallery %s serving %s on %s", version, lib.Root(), strings.Join(listeners.URLs(), " and "))
	err = listeners.Serve(ctx, srv.Handler())
	log.Printf("shutting down")
	return err
}
