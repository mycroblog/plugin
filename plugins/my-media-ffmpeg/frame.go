package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	mediav1 "github.com/mycroblog/plugin/gen/my/plugin/media/v1"
	"github.com/mycroblog/plugin/internal/media"
)

// The frame that stands for a video (media.proto, Frame): the most representative, as FFmpeg's thumbnail filter picks
// it, of those sampled near the start, so that a video that fades in from black does not get a black poster.
const (
	// frameSeconds is how much of the start of the video is decoded, in seconds.
	frameSeconds = 3
	// frameInterval is the least time between two sampled frames, in seconds.
	frameInterval = 0.1
	// frameBufferBytes bounds the frames held to choose from, which are scaled already, at 3 bytes per pixel.
	frameBufferBytes = 256 << 20
	// maxJPEGSide is the longest side that FFmpeg's JPEG encoder writes.
	maxJPEGSide = 65500
	// jpegFilter converts to what a JPEG holds, full-range BT.601, whatever the matrix of the video.
	jpegFilter = "scale=out_color_matrix=bt601:out_range=pc,format=yuvj444p"
)

var _ media.AVFramer = (*Remuxer)(nil)

// MakesFrames implements media.AVFramer.
func (r *Remuxer) MakesFrames() bool { return r.Frames }

// Frame implements media.AVFramer.
func (r *Remuxer) Frame(ctx context.Context, in media.Video) (media.FrameResult, error) {
	res, err := r.frame(ctx, in)
	if e := (*errRefused)(nil); errors.As(err, &e) {
		return media.FrameResult{Outcome: e.outcome}, nil
	}
	return res, err
}

func (r *Remuxer) frame(ctx context.Context, in media.Video) (media.FrameResult, error) {
	format, err := media.SniffAVFile(in.Path)
	if err != nil {
		return media.FrameResult{}, err
	}
	if format != mediav1.Format_FORMAT_MP4 && format != mediav1.Format_FORMAT_WEBM {
		return media.FrameResult{}, refuse(mediav1.Outcome_OUTCOME_UNSUPPORTED_FORMAT, "neither an MP4 nor a WebM")
	}
	demuxer := containers[format].demuxer
	p, err := r.probe(ctx, demuxer, in.Path)
	if err != nil {
		return media.FrameResult{}, err
	}
	s := p.videoStream(0)
	switch {
	case s.CodecType == "":
		return media.FrameResult{}, refuse(mediav1.Outcome_OUTCOME_CORRUPT, "no video stream")
	case s.CodecName == "" || s.CodecName == "unknown":
		return media.FrameResult{}, refuse(mediav1.Outcome_OUTCOME_UNSUPPORTED_CODEC, "an unknown video codec")
	case s.Width <= 0 || s.Height <= 0:
		return media.FrameResult{}, refuse(mediav1.Outcome_OUTCOME_CORRUPT, "a video of %d×%d", s.Width, s.Height)
	}
	// The limit is that of the frame, but nothing else bounds what decoding a video of another server costs.
	l := in.Head.GetLimits()
	if mp := l.GetMaxPixels(); mp > 0 && int64(s.Width)*int64(s.Height) > mp {
		return media.FrameResult{}, refuse(mediav1.Outcome_OUTCOME_DIMENSIONS, "%d×%d, more than %d pixels", s.Width, s.Height, mp)
	}

	w, h := s.displaySize()
	fw, fh := frameSize(w, h, in.Head.GetBox(), l)
	path := filepath.Join(in.Dir, "frame.jpg")
	if err := r.writeFrame(ctx, demuxer, in.Path, path, s, fw, fh); err != nil {
		return media.FrameResult{}, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return media.FrameResult{}, err
	}
	if mb := l.GetMaxBytes(); mb > 0 && fi.Size() > mb {
		return media.FrameResult{}, refuse(mediav1.Outcome_OUTCOME_TOO_LARGE, "a frame of %d bytes, more than %d", fi.Size(), mb)
	}
	return media.FrameResult{
		Outcome: mediav1.Outcome_OUTCOME_OK, Width: int32(w), Height: int32(h),
		Frame: media.Output{Output: mediav1.Output_OUTPUT_FRAME, Format: mediav1.Format_FORMAT_JPEG, Width: int32(fw), Height: int32(fh), Path: path},
	}, nil
}

// writeFrame writes the frame of the video stream s that stands for it to path, as a JPEG of w × h. When none of the
// start decodes, such as for a picture that starts after the sound, it takes the first frame that does.
func (r *Remuxer) writeFrame(ctx context.Context, demuxer, in, path string, s stream, w, h int) error {
	sampled := fmt.Sprintf("select='isnan(prev_selected_t)+gte(t-prev_selected_t,%g)',%s", frameInterval, r.frameFilter(s, w, h))
	if n := min(frameSeconds/frameInterval, frameBufferBytes/(3*float64(w)*float64(h))); n >= 2 {
		sampled += ",thumbnail=n=" + strconv.Itoa(int(n))
	}
	err := r.writeJPEG(ctx, []string{"-f", demuxer, "-t", strconv.Itoa(frameSeconds), "-i", in}, sampled, path)
	if err == nil || ctx.Err() != nil {
		return err
	}
	err = r.writeJPEG(ctx, []string{"-f", demuxer, "-i", in}, sdrFrameFilter(s, w, h)+","+jpegFilter, path)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "no decoder found") {
		return refuse(mediav1.Outcome_OUTCOME_UNSUPPORTED_CODEC, "no decoder of %s", s.CodecName)
	}
	return err
}

// writeJPEG writes the first frame that filter makes of the first video stream of input to path.
func (r *Remuxer) writeJPEG(ctx context.Context, input []string, filter, path string) error {
	args := append([]string{"-nostdin", "-hide_banner", "-v", "error", "-max_error_rate", "1"}, input...)
	args = append(args, "-map", "0:V:0", "-vf", filter, "-frames:v", "1", "-map_metadata", "-1",
		"-fflags", "+bitexact", "-flags:v", "+bitexact", "-c:v", "mjpeg", "-q:v", "2", "-f", "image2", "-update", "1", "-y", path)
	if err := r.ffmpeg(ctx, args...); err != nil {
		return err
	}
	// FFmpeg may succeed without a frame to write.
	if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
		return refuse(mediav1.Outcome_OUTCOME_CORRUPT, "no frame decodes")
	}
	return nil
}

// frameFilter returns the filters that scale a frame of s to w × h, turned already by FFmpeg, and convert it for a JPEG,
// tone-mapped to SDR when it is HDR and FFmpeg can.
func (r *Remuxer) frameFilter(s stream, w, h int) string {
	if !r.tonemaps || !slices.Contains(hdrTransfers, s.ColorTransfer) {
		return sdrFrameFilter(s, w, h) + "," + jpegFilter
	}
	// zscale refuses a video that leaves its primaries or its matrix out; an HDR one is in BT.2020.
	known := func(v, otherwise string) string {
		if v == "" || v == "unknown" {
			return otherwise
		}
		return v
	}
	return fmt.Sprintf("scale=%d:%d,setsar=1,setparams=color_primaries=%s:color_trc=%s:colorspace=%s,%s,%s", w, h,
		known(s.ColorPrimaries, "bt2020"), s.ColorTransfer, known(s.ColorSpace, "bt2020nc"), hdrFilter, jpegFilter)
}

// sdrFrameFilter returns the filters that scale a frame of s to w × h.
func sdrFrameFilter(s stream, w, h int) string {
	filter := fmt.Sprintf("scale=%d:%d,setsar=1", w, h)
	if (s.ColorSpace == "" || s.ColorSpace == "unknown") && s.Height >= 720 {
		// Players read an HD video that does not say its matrix as BT.709; FFmpeg would take BT.601.
		filter = "setparams=colorspace=bt709," + filter
	}
	return filter
}

// displaySize returns the dimensions of s as it plays: with square pixels, the longer way so that no side shrinks, and
// after its rotation.
func (s stream) displaySize() (w, h int) {
	w, h = s.Width, s.Height
	if n, d, ok := strings.Cut(s.SampleAspectRatio, ":"); ok {
		num, _ := strconv.ParseFloat(n, 64)
		den, _ := strconv.ParseFloat(d, 64)
		if num > 0 && den > 0 {
			if sar := num / den; sar >= 1 {
				w = int(math.Round(float64(w) * sar))
			} else {
				h = int(math.Round(float64(h) / sar))
			}
		}
	}
	for _, d := range s.SideData {
		// FFmpeg turns the frames by a quarter for an angle within a degree of it.
		if a := math.Abs(math.Mod(d.Rotation, 180)); a > 89 && a < 91 {
			return h, w
		}
	}
	return w, h
}

// frameSize returns the dimensions of the frame of a w × h video: scaled down to fit the box, never cropped, and the
// limits of an image.
func frameSize(w, h int, box *mediav1.Box, l *mediav1.Limits) (int, int) {
	side := int32(maxJPEGSide)
	if ms := l.GetMaxSide(); ms > 0 {
		side = min(side, ms)
	}
	fw, fh := w, h
	for _, b := range []*mediav1.Box{
		{MaxPixels: box.GetMaxPixels(), Width: box.GetWidth(), Height: box.GetHeight()},
		{MaxPixels: l.GetMaxPixels()},
		{Width: side, Height: side},
	} {
		// Each from the dimensions of the video, so that the roundings do not add up.
		if t := media.Plan(w, h, b, 0, 0); t.Width < fw || t.Height < fh {
			fw, fh = t.Width, t.Height
		}
	}
	return fw, fh
}
