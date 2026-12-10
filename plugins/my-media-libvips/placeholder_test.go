package main

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	mediav1 "github.com/mycroblog/plugin/gen/my/plugin/media/v1"
	"github.com/mycroblog/plugin/internal/media"
)

func placeholder(t *testing.T, c *Converter, head *mediav1.ProcessHead, data []byte) (media.ImageResult, []string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "input")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	head.Size = int64(len(data))
	res, err := c.Placeholder(context.Background(), media.Image{Head: head, Path: path, Dir: dir})
	if err != nil {
		t.Fatalf("Placeholder: %v", err)
	}
	var files []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		files = append(files, e.Name())
	}
	return res, files
}

// Placeholder answers the dimensions and the blurhash that Process does, and encodes no output.
func TestPlaceholderIsProcess(t *testing.T) {
	c := converter(t)
	transparent := image.NewNRGBA(image.Rect(0, 0, 500, 300))
	for i := range transparent.Pix {
		transparent.Pix[i] = byte(i % 251)
	}
	var avatar bytes.Buffer
	if err := png.Encode(&avatar, transparent); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name    string
		purpose mediav1.Purpose
		data    []byte
		w, h    int32
	}{
		// EXIF orientation 6 turns the 1200×800 photo upright to 800×1200.
		{"rotated photo", mediav1.Purpose_PURPOSE_ATTACHMENT, photo(t, 1200, 800, 6, iccProfile(t)), 800, 1200},
		{"transparent avatar, cropped", mediav1.Purpose_PURPOSE_AVATAR, avatar.Bytes(), 500, 300},
		{"animated GIF", mediav1.Purpose_PURPOSE_ATTACHMENT, animatedGIF(t, 120, 80), 120, 80},
	} {
		t.Run(tt.name, func(t *testing.T) {
			want := process(t, c, attachment(tt.purpose), tt.data)
			got, files := placeholder(t, c, attachment(tt.purpose), tt.data)
			if got.Outcome != mediav1.Outcome_OUTCOME_OK || got.Width != tt.w || got.Height != tt.h {
				t.Errorf("placeholder = %v %d×%d, want OK %d×%d", got.Outcome, got.Width, got.Height, tt.w, tt.h)
			}
			if got.Width != want.Width || got.Height != want.Height || got.Blurhash != want.Blurhash {
				t.Errorf("placeholder = %d×%d %q, Process = %d×%d %q", got.Width, got.Height, got.Blurhash, want.Width, want.Height, want.Blurhash)
			}
			if len(got.Outputs) != 0 {
				t.Errorf("%d outputs", len(got.Outputs))
			}
			for _, f := range files {
				if f != "input" {
					t.Errorf("a file was left in the directory of the call: %s", f)
				}
			}
		})
	}
}

func TestPlaceholderRefused(t *testing.T) {
	c := converter(t)
	good := photo(t, 64, 64, 1, nil)
	small := attachment(mediav1.Purpose_PURPOSE_ATTACHMENT)
	small.Limits.MaxSide = 32
	twoFrames := attachment(mediav1.Purpose_PURPOSE_ATTACHMENT)
	twoFrames.Limits.MaxFrames = 2
	for _, tt := range []struct {
		name string
		head *mediav1.ProcessHead
		data []byte
		want mediav1.Outcome
	}{
		{"BMP", attachment(mediav1.Purpose_PURPOSE_ATTACHMENT), []byte("BM\x00\x00\x00\x00\x00\x00\x00\x00"), mediav1.Outcome_OUTCOME_UNSUPPORTED_FORMAT},
		{"JPEG cut short", attachment(mediav1.Purpose_PURPOSE_ATTACHMENT), good[:len(good)*2/3], mediav1.Outcome_OUTCOME_CORRUPT},
		{"wider than the limit", small, good, mediav1.Outcome_OUTCOME_DIMENSIONS},
		{"more frames than the limit", twoFrames, animatedGIF(t, 120, 80), mediav1.Outcome_OUTCOME_DIMENSIONS},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if res, _ := placeholder(t, c, tt.head, tt.data); res.Outcome != tt.want || res.Blurhash != "" {
				t.Errorf("outcome = %v %q, want %v alone", res.Outcome, res.Blurhash, tt.want)
			}
		})
	}
}
