// Command my-media-ffmpeg is a media plugin of mycroblog/my that implements MediaService.Remux (video and audio) and
// MediaService.Frame (video) with FFmpeg.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"runtime"
	"strconv"
	"syscall"

	"github.com/mycroblog/plugin/internal/media"
	"github.com/mycroblog/plugin/internal/probe"
	"github.com/mycroblog/plugin/internal/server"
)

func main() {
	var cfg server.Config
	cfg.RegisterFlags(flag.CommandLine)
	var opts media.Options
	flag.IntVar(&opts.Concurrency, "concurrency", runtime.NumCPU(), "files processed at once; further calls wait")
	r := &Remuxer{}
	flag.StringVar(&r.FFmpeg, "ffmpeg", "ffmpeg", "the ffmpeg command")
	flag.StringVar(&r.FFprobe, "ffprobe", "ffprobe", "the ffprobe command")
	flag.BoolVar(&r.HEVC, "hevc", true, "convert HEVC videos to H.264, when FFmpeg can; the server then accepts them")
	flag.BoolVar(&r.Frames, "frames", true, "make frames of videos; the server then downloads each remote video without a poster to make one")
	flag.StringVar(&r.Preset, "h264-preset", defaultPreset, "the libx264 preset of a conversion to H.264")
	flag.Parse()

	if err := r.check(); err != nil {
		fmt.Fprintln(os.Stderr, "my-media-ffmpeg:", err)
		os.Exit(2)
	}
	switch {
	case r.convertsHEVC:
		slog.Info("converting HEVC videos to H.264", slog.String("preset", r.Preset))
	case r.HEVC:
		slog.Warn("not converting HEVC videos: the server refuses them", slog.Any("reason", r.hevcErr))
	}
	opts.AV = r

	mux := http.NewServeMux()
	mux.Handle(probe.NewHandler())
	mux.Handle(media.NewHandler(opts))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := server.Run(ctx, cfg, mux); err != nil {
		fmt.Fprintln(os.Stderr, "my-media-ffmpeg:", err)
		os.Exit(1)
	}
}

var versionRE = regexp.MustCompile(`^ff(?:mpeg|probe) version n?(\d+)\.`)

// check refuses to start with commands that would fail every call: FFmpeg 7 or later, with the encoders of covers and
// frames. With Remuxer.HEVC, it then grants the conversion of HEVC when FFmpeg can make it (checkHEVC), and keeps why not otherwise.
func (r *Remuxer) check() error {
	var errs []error
	for flagName, cmd := range map[string]string{"-ffmpeg": r.FFmpeg, "-ffprobe": r.FFprobe} {
		out, err := exec.Command(cmd, "-version").Output()
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %s: %w", flagName, cmd, err))
			continue
		}
		m := versionRE.FindSubmatch(out)
		if m == nil {
			errs = append(errs, fmt.Errorf("%s: %s does not say its version", flagName, cmd))
			continue
		}
		if major, _ := strconv.Atoi(string(m[1])); major < 7 {
			errs = append(errs, fmt.Errorf("%s: %s is FFmpeg %d, not 7 or later", flagName, cmd, major))
		}
	}
	if len(errs) == 0 {
		out, _ := exec.Command(r.FFmpeg, "-hide_banner", "-encoders").Output()
		for _, enc := range []string{"mjpeg", "png"} {
			if !regexp.MustCompile(`(?m)^ V\S* ` + enc + ` `).Match(out) {
				errs = append(errs, fmt.Errorf("-ffmpeg: %s has no %s encoder, which cover pictures and frames need", r.FFmpeg, enc))
			}
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if r.Preset == "" {
		r.Preset = defaultPreset
	}
	r.tonemaps = r.checkTonemap(context.Background()) == nil
	if r.HEVC {
		r.hevcErr = r.checkHEVC(context.Background())
		r.convertsHEVC = r.hevcErr == nil
	}
	return nil
}
