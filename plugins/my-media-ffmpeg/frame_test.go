package main

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"

	mediav1 "github.com/mycroblog/plugin/gen/my/plugin/media/v1"
	"github.com/mycroblog/plugin/internal/media"
)

// frameHead is what the server sends: the limits of an image, and the box of a small still.
func frameHead() *mediav1.FrameHead {
	return &mediav1.FrameHead{
		Limits: &mediav1.Limits{MaxBytes: 16 << 20, MaxSide: 16384, MaxPixels: 7680 * 4320, MaxFrames: 1000},
		Box:    &mediav1.Box{MaxPixels: 160 * 120},
	}
}

func takeFrame(t *testing.T, r *Remuxer, head *mediav1.FrameHead, data []byte) media.FrameResult {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "input")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	head.Size = int64(len(data))
	res, err := r.Frame(context.Background(), media.Video{Head: head, Path: path, Dir: dir})
	if err != nil {
		t.Fatalf("Frame: %v", err)
	}
	return res
}

// picture returns the frame of res, and checks that it is the JPEG that its output declares.
func picture(t *testing.T, res media.FrameResult) (image.Image, []byte) {
	t.Helper()
	if res.Outcome != mediav1.Outcome_OUTCOME_OK {
		t.Fatalf("outcome = %v", res.Outcome)
	}
	data, err := os.ReadFile(res.Frame.Path)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("the frame is not a JPEG: %v", err)
	}
	o, b := res.Frame, img.Bounds()
	if o.Output != mediav1.Output_OUTPUT_FRAME || o.Format != mediav1.Format_FORMAT_JPEG || int(o.Width) != b.Dx() || int(o.Height) != b.Dy() {
		t.Errorf("output %v %v %d×%d, of a JPEG of %d×%d", o.Output, o.Format, o.Width, o.Height, b.Dx(), b.Dy())
	}
	return img, data
}

// near reports whether the pixel of img at (x, y), as fractions of its sides, is c within a tolerance.
func near(img image.Image, x, y float64, c color.RGBA, tolerance int) bool {
	b := img.Bounds()
	r, g, bl, _ := img.At(int(x*float64(b.Dx())), int(y*float64(b.Dy()))).RGBA()
	for _, d := range []int{int(r>>8) - int(c.R), int(g>>8) - int(c.G), int(bl>>8) - int(c.B)} {
		if max(d, -d) > tolerance {
			return false
		}
	}
	return true
}

var (
	red  = color.RGBA{R: 255, A: 255}
	blue = color.RGBA{B: 255, A: 255}
)

// halves is a lavfi input whose left half is red and right half blue.
func halves(size string) []string {
	return []string{"-f", "lavfi", "-i", "color=red:size=" + size + ":rate=30:duration=1,format=gbrp,drawbox=x=iw/2:w=iw/2:h=ih:color=blue:t=fill"}
}

func TestFrame(t *testing.T) {
	r := remuxer(t)
	bt709 := []string{"-vf", "scale=out_color_matrix=bt709,format=yuv420p", "-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709"}
	for _, tt := range []struct {
		name string
		size string
		args []string
		// w × h is the video as it plays, and fw × fh the frame.
		w, h, fw, fh int32
	}{
		{"H.264", "320x240", append(bt709, "-c:v", "libx264", "-f", "mp4"), 320, 240, 160, 120},
		{"small", "64x48", append(bt709, "-c:v", "libx264", "-f", "mp4"), 64, 48, 64, 48},
		// An HD video that does not say its matrix is BT.709.
		{"HD without a matrix", "1280x720", []string{"-vf", "scale=out_color_matrix=bt709,format=yuv420p,setparams=colorspace=unknown", "-c:v", "libx264", "-f", "mp4"}, 1280, 720, 184, 103},
		{"pixels twice as wide", "160x240", []string{"-vf", "format=yuv420p,setsar=2/1", "-c:v", "libx264", "-f", "mp4"}, 320, 240, 160, 120},
		{"pixels twice as tall", "320x120", []string{"-vf", "format=yuv420p,setsar=1/2", "-c:v", "libx264", "-f", "mp4"}, 320, 240, 160, 120},
		{"HEVC", "320x240", []string{"-pix_fmt", "yuv420p", "-c:v", "libx265", "-x265-params", "log-level=error", "-f", "mp4"}, 320, 240, 160, 120},
		// Codecs that Remux refuses.
		{"MPEG-4 Part 2", "320x240", []string{"-c:v", "mpeg4", "-f", "mp4"}, 320, 240, 160, 120},
		{"ProRes", "320x240", []string{"-c:v", "prores_ks", "-f", "mov"}, 320, 240, 160, 120},
		{"VP9", "320x240", []string{"-pix_fmt", "yuv420p", "-c:v", "libvpx-vp9", "-f", "webm"}, 320, 240, 160, 120},
		{"one frame", "320x240", []string{"-frames:v", "1", "-pix_fmt", "yuv420p", "-c:v", "libx264", "-f", "mp4"}, 320, 240, 160, 120},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			n := len(tt.args) - 2
			args := append(append(append(halves(tt.size), tt.args[:n]...), meta...), tt.args[n:]...)
			data := generate(t, "in", args...)
			res := takeFrame(t, r, frameHead(), data)
			img, frame := picture(t, res)
			if res.Width != tt.w || res.Height != tt.h || res.Frame.Width != tt.fw || res.Frame.Height != tt.fh {
				t.Errorf("a frame of %d×%d, of a video of %d×%d, want %d×%d of %d×%d", res.Frame.Width, res.Frame.Height, res.Width, res.Height, tt.fw, tt.fh, tt.w, tt.h)
			}
			if !near(img, 0.25, 0.5, red, 12) || !near(img, 0.75, 0.5, blue, 12) {
				t.Errorf("left %v, right %v, want red and blue", img.At(int(tt.fw)/4, int(tt.fh)/2), img.At(int(tt.fw)*3/4, int(tt.fh)/2))
			}
			noSecrets(t, "frame", frame)
			if _, again := picture(t, takeFrame(t, r, frameHead(), data)); !bytes.Equal(frame, again) {
				t.Error("the frame differs between two calls")
			}
		})
	}
}

func TestFrameRotated(t *testing.T) {
	r := remuxer(t)
	path := filepath.Join(t.TempDir(), "landscape.mp4")
	os.WriteFile(path, generate(t, "in.mp4", append(halves("320x240"), "-pix_fmt", "yuv420p", "-c:v", "libx264")...), 0o600)
	for _, tt := range []struct {
		// rotation is counterclockwise, as FFmpeg counts it.
		rotation    string
		w, h        int32
		top, bottom color.RGBA
	}{
		{"90", 240, 320, blue, red},
		{"-90", 240, 320, red, blue},
	} {
		data := generate(t, "in.mp4", "-display_rotation:v:0", tt.rotation, "-i", path, "-c", "copy")
		res := takeFrame(t, r, frameHead(), data)
		img, _ := picture(t, res)
		if res.Width != tt.w || res.Height != tt.h || res.Frame.Width != 120 || res.Frame.Height != 160 {
			t.Errorf("%s°: a frame of %d×%d, of a video of %d×%d", tt.rotation, res.Frame.Width, res.Frame.Height, res.Width, res.Height)
		}
		if !near(img, 0.5, 0.25, tt.top, 12) || !near(img, 0.5, 0.75, tt.bottom, 12) {
			t.Errorf("%s°: turned the wrong way", tt.rotation)
		}
	}
	data := generate(t, "in.mp4", "-display_rotation:v:0", "180", "-i", path, "-c", "copy")
	res := takeFrame(t, r, frameHead(), data)
	if img, _ := picture(t, res); res.Width != 320 || res.Height != 240 || !near(img, 0.25, 0.5, blue, 12) {
		t.Errorf("180°: a video of %d×%d, or turned the wrong way", res.Width, res.Height)
	}
}

func TestFrameHDR(t *testing.T) {
	r := remuxer(t)
	if !r.tonemaps {
		skip(t, "FFmpeg has no zscale or tonemap filter")
	}
	// A red of BT.2020, which plays more vivid than its samples read as BT.709.
	data := generate(t, "in.mp4", "-f", "lavfi", "-i", "color=0xB04040:size=320x240:rate=30:duration=1", "-pix_fmt", "yuv420p10le", "-c:v", "libx265",
		"-x265-params", "log-level=error:colorprim=bt2020:transfer=arib-std-b67:colormatrix=bt2020nc",
		"-color_primaries", "bt2020", "-color_trc", "arib-std-b67", "-colorspace", "bt2020nc")
	mapped, _ := picture(t, takeFrame(t, r, frameHead(), data))
	plain := *r
	plain.tonemaps = false
	unmapped, _ := picture(t, takeFrame(t, &plain, frameHead(), data))
	if !near(unmapped, 0.5, 0.5, color.RGBA{R: 0xB0, G: 0x40, B: 0x40}, 6) {
		t.Errorf("without tone mapping: %v, want the red of the samples", unmapped.At(80, 60))
	}
	if !near(mapped, 0.5, 0.5, color.RGBA{R: 196, G: 1, B: 45}, 12) {
		t.Errorf("tone-mapped: %v, want a vivid red", mapped.At(80, 60))
	}
}

func TestFrameChoice(t *testing.T) {
	r := remuxer(t)
	// Half a second of black before the picture.
	intro := generate(t, "in.mp4", "-f", "lavfi", "-i", "color=black:size=320x240:rate=30:duration=0.5", "-f", "lavfi", "-i", "color=red:size=320x240:rate=30:duration=2",
		"-filter_complex", "[0][1]concat=n=2,format=yuv420p", "-c:v", "libx264")
	if img, _ := picture(t, takeFrame(t, r, frameHead(), intro)); !near(img, 0.5, 0.5, red, 12) {
		t.Errorf("the frame of a video that starts black is %v, want red", img.At(80, 60))
	}
	// A picture that starts after the part that is sampled.
	late := generate(t, "in.webm", "-f", "lavfi", "-i", "sine=duration=6", "-itsoffset", "5", "-f", "lavfi", "-i", "color=red:size=320x240:rate=30:duration=1",
		"-map", "0", "-map", "1", "-c:a", "libopus", "-c:v", "libvpx-vp9", "-pix_fmt", "yuv420p")
	if img, _ := picture(t, takeFrame(t, r, frameHead(), late)); !near(img, 0.5, 0.5, red, 12) {
		t.Errorf("the frame of a video that starts late is %v, want red", img.At(80, 60))
	}
}

func TestFrameRefused(t *testing.T) {
	r := remuxer(t)
	h264 := generate(t, "in.mp4", append(halves("320x240"), "-pix_fmt", "yuv420p", "-c:v", "libx264", "-movflags", "+faststart")...)
	mdat := bytes.Index(h264, []byte("mdat")) + 4
	small := frameHead()
	small.Limits.MaxPixels = 160 * 120
	short := frameHead()
	short.Limits.MaxBytes = 100
	for _, tt := range []struct {
		name string
		head *mediav1.FrameHead
		data []byte
		want mediav1.Outcome
	}{
		{"MP3", frameHead(), generate(t, "in.mp3", "-f", "lavfi", "-i", "sine=duration=1"), mediav1.Outcome_OUTCOME_UNSUPPORTED_FORMAT},
		{"sound only", frameHead(), generate(t, "in.m4a", "-f", "lavfi", "-i", "sine=duration=1", "-c:a", "aac"), mediav1.Outcome_OUTCOME_CORRUPT},
		{"unknown codec", frameHead(), bytes.ReplaceAll(h264, []byte("avc1\x00"), []byte("zzzz\x00")), mediav1.Outcome_OUTCOME_UNSUPPORTED_CODEC},
		{"truncated index", frameHead(), h264[:200], mediav1.Outcome_OUTCOME_CORRUPT},
		{"garbage samples", frameHead(), append(bytes.Clone(h264[:mdat]), bytes.Repeat([]byte{0xA5, 0x3C, 0x99}, (len(h264)-mdat)/3)...), mediav1.Outcome_OUTCOME_CORRUPT},
		{"more pixels than the limit", small, h264, mediav1.Outcome_OUTCOME_DIMENSIONS},
		{"a frame longer than the limit", short, h264, mediav1.Outcome_OUTCOME_TOO_LARGE},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if res := takeFrame(t, r, tt.head, tt.data); res.Outcome != tt.want || res.Frame.Path != "" {
				t.Errorf("outcome = %v with the frame %q, want %v and none", res.Outcome, res.Frame.Path, tt.want)
			}
		})
	}
}

func TestFrameSize(t *testing.T) {
	for _, tt := range []struct {
		name   string
		w, h   int
		box    *mediav1.Box
		limits *mediav1.Limits
		fw, fh int
	}{
		{"no bounds", 1920, 1080, nil, nil, 1920, 1080},
		{"area", 1920, 1080, &mediav1.Box{MaxPixels: 480 * 270}, nil, 480, 270},
		{"sides", 1920, 1080, &mediav1.Box{Width: 640, Height: 640}, nil, 640, 360},
		{"a crop is not one", 1920, 1080, &mediav1.Box{Width: 400, Height: 400, Crop: true}, nil, 400, 225},
		{"longest side", 1920, 1080, nil, &mediav1.Limits{MaxSide: 960}, 960, 540},
		{"the tighter of both", 1920, 1080, &mediav1.Box{Width: 640, Height: 640}, &mediav1.Limits{MaxSide: 960}, 640, 360},
		{"not enlarged", 64, 48, &mediav1.Box{Width: 640, Height: 640}, nil, 64, 48},
	} {
		if fw, fh := frameSize(tt.w, tt.h, tt.box, tt.limits); fw != tt.fw || fh != tt.fh {
			t.Errorf("%s: %d×%d, want %d×%d", tt.name, fw, fh, tt.fw, tt.fh)
		}
	}
}
