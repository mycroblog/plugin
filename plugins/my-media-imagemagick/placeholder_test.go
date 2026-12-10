package main

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/gif"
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
	anim := &gif.GIF{}
	for i := range 3 {
		frame := image.NewPaletted(image.Rect(0, 0, 120, 80), color.Palette{color.Black, color.White, color.RGBA{255, 0, 0, 255}})
		for p := range frame.Pix {
			frame.Pix[p] = uint8((p/40 + i) % 3)
		}
		anim.Image = append(anim.Image, frame)
		anim.Delay = append(anim.Delay, 10)
	}
	var animated bytes.Buffer
	if err := gif.EncodeAll(&animated, anim); err != nil {
		t.Fatal(err)
	}
	apng := buildAPNG(t, 120, 80, true, []testFrame{
		{rect: image.Rect(0, 0, 120, 80), c: red, delayNum: 1, delay: 10},
		{rect: image.Rect(20, 20, 60, 60), c: green, delayNum: 1, delay: 10},
	})

	for _, tt := range []struct {
		name    string
		purpose mediav1.Purpose
		data    []byte
		w, h    int32
	}{
		// EXIF orientation 6 turns the 1200×800 photo upright to 800×1200.
		{"rotated photo", mediav1.Purpose_PURPOSE_ATTACHMENT, photo(t, 1200, 800, 6, iccProfile(t)), 800, 1200},
		{"transparent avatar, cropped", mediav1.Purpose_PURPOSE_AVATAR, avatar.Bytes(), 500, 300},
		{"animated GIF", mediav1.Purpose_PURPOSE_ATTACHMENT, animated.Bytes(), 120, 80},
		{"APNG", mediav1.Purpose_PURPOSE_ATTACHMENT, apng, 120, 80},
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
				if filepath.Ext(f) == ".webp" || filepath.Ext(f) == ".jpeg" || filepath.Ext(f) == ".gif" {
					t.Errorf("an output was encoded: %s", f)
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
	for _, tt := range []struct {
		name string
		head *mediav1.ProcessHead
		data []byte
		want mediav1.Outcome
	}{
		{"BMP", attachment(mediav1.Purpose_PURPOSE_ATTACHMENT), []byte("BM\x00\x00\x00\x00\x00\x00\x00\x00"), mediav1.Outcome_OUTCOME_UNSUPPORTED_FORMAT},
		{"JPEG header only", attachment(mediav1.Purpose_PURPOSE_ATTACHMENT), good[:20], mediav1.Outcome_OUTCOME_CORRUPT},
		{"wider than the limit", small, good, mediav1.Outcome_OUTCOME_DIMENSIONS},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if res, _ := placeholder(t, c, tt.head, tt.data); res.Outcome != tt.want || res.Blurhash != "" {
				t.Errorf("outcome = %v %q, want %v alone", res.Outcome, res.Blurhash, tt.want)
			}
		})
	}
}
