package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"

	mediav1 "github.com/mycroblog/plugin/gen/my/plugin/media/v1"
)

// The conversion of a video track to H.264 (media.proto, Remux): libx264 at a constant quality, under a ceiling of
// bitrate that keeps the file within limits.max_bytes. Every other stream is copied, as in a remux.
const (
	// defaultPreset is the libx264 preset of Remuxer.Preset: fast enough for a minute of 4K within the server's default
	// plugin_media_video_timeout (4m) on a few cores.
	defaultPreset = "veryfast"
	// crf is the constant quality a conversion aims at, below the ceiling: libx264's default.
	crf = "23"
	// encoderThreads is the fixed number of threads of libx264, whose output depends on it: the same input gives the
	// same output, whichever machine the plugin runs on.
	encoderThreads = "8"
	// minBitrate is the least bitrate of a converted track, in bits per second; a file whose other streams leave less
	// than that is refused as too large.
	minBitrate = 100_000
	// copiedBitrate stands for the bitrate of a copied stream that ffprobe does not tell, in bits per second.
	copiedBitrate = 512_000
)

// The filters of a converted track: 8-bit 4:2:0, which every player decodes, and an HDR video (HLG or PQ, as phones
// record, Dolby Vision's base layer included) tone-mapped to SDR in BT.709, so that it does not play washed out.
const (
	sdrFilter = "format=yuv420p"
	hdrFilter = "zscale=t=linear:npl=100,format=gbrpf32le,zscale=p=bt709,tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv,format=yuv420p"
)

// hdrTransfers are the transfer characteristics, by FFmpeg's names, of the HDR videos that hdrFilter tone-maps.
var hdrTransfers = []string{"arib-std-b67", "smpte2084"}

// convertArgs returns the options of ffmpeg that convert the video streams of p in a convertible codec to H.264, after
// "-c copy", or none when it has no such stream. The bitrate of each is bounded so that the file, its copied streams
// included, fits maxBytes (0 for no limit) with the libx264 buffer full, less room for the container. A file of unknown
// duration is converted at constant quality alone; Remux checks the size of the output in any case.
func (r *Remuxer) convertArgs(p probed, convertible []string, maxBytes int64) ([]string, error) {
	var converted []int // indexes among the output video streams, which -map 0:V? maps in order
	var copiedBits float64
	i := 0
	for _, s := range p.Streams {
		switch {
		case s.CodecType == "video" && s.Disposition.AttachedPic == 1:
			continue
		case s.CodecType == "video" && slices.Contains(convertible, s.CodecName):
			converted = append(converted, i)
		case s.CodecType == "video" || s.CodecType == "audio":
			b, err := strconv.ParseFloat(s.BitRate, 64)
			if err != nil || b <= 0 {
				b = copiedBitrate
			}
			copiedBits += b
		}
		if s.CodecType == "video" {
			i++
		}
	}
	if len(converted) == 0 {
		return nil, nil
	}

	maxrate := 0.0
	if d := p.duration(); maxBytes > 0 && d > 0 {
		// The buffer of libx264 (bufsize, two seconds of maxrate) may be full at the end of the file: over d seconds a
		// track takes maxrate × (d + 2) bits at most.
		budget := float64(maxBytes)*8*0.98 - 256<<10*8 - copiedBits*d
		maxrate = budget / float64(len(converted)) / (d + 2)
		if maxrate < minBitrate {
			return nil, refuse(mediav1.Outcome_OUTCOME_TOO_LARGE, "%.0f bits per second left to convert to H.264 within %d bytes", maxrate, maxBytes)
		}
	}

	preset := r.Preset
	if preset == "" {
		preset = defaultPreset
	}
	var args []string
	for _, n := range converted {
		v := "v:" + strconv.Itoa(n)
		filter := sdrFilter
		if slices.Contains(hdrTransfers, p.videoStream(n).ColorTransfer) {
			filter = hdrFilter
			args = append(args, "-color_primaries:"+v, "bt709", "-color_trc:"+v, "bt709", "-colorspace:"+v, "bt709")
		}
		args = append(args, "-c:"+v, "libx264", "-filter:"+v, filter, "-preset:"+v, preset, "-crf:"+v, crf,
			"-profile:"+v, "high", "-threads:"+v, encoderThreads)
		if maxrate > 0 {
			rate := strconv.FormatInt(int64(maxrate), 10)
			args = append(args, "-maxrate:"+v, rate, "-bufsize:"+v, strconv.FormatInt(int64(maxrate)*2, 10))
		}
	}
	return args, nil
}

// videoStream returns the nth video stream of p that is not an attached picture: the nth video stream of the output.
func (p probed) videoStream(n int) stream {
	for _, s := range p.Streams {
		if s.CodecType != "video" || s.Disposition.AttachedPic == 1 {
			continue
		}
		if n == 0 {
			return s
		}
		n--
	}
	return stream{}
}

// checkHEVC reports why FFmpeg cannot convert HEVC to H.264 as convertArgs does, or nil when it can: it needs the HEVC
// decoder, the libx264 encoder, and the zscale and tonemap filters (libzimg) of HDR videos.
func (r *Remuxer) checkHEVC(ctx context.Context) error {
	return errors.Join(r.checkParts(ctx,
		part{"-decoders", "decoder", "hevc", `(?m)^ V\S* hevc `},
		part{"-encoders", "encoder", "libx264", `(?m)^ V\S* libx264 `},
	), r.checkTonemap(ctx))
}

// checkTonemap reports why FFmpeg cannot run hdrFilter, or nil when it can.
func (r *Remuxer) checkTonemap(ctx context.Context) error {
	return r.checkParts(ctx,
		part{"-filters", "filter", "zscale", `(?m)^ \S+ zscale `},
		part{"-filters", "filter", "tonemap", `(?m)^ \S+ tonemap `},
	)
}

// part is a part of FFmpeg that a build may lack: the option that lists its kind, and the pattern of its line there.
type part struct {
	list, kind, name, pattern string
}

// checkParts reports which of the parts FFmpeg lacks, or nil when it has them all.
func (r *Remuxer) checkParts(ctx context.Context, parts ...part) error {
	var errs []error
	for _, c := range parts {
		out, err := exec.CommandContext(ctx, r.FFmpeg, "-hide_banner", c.list).Output()
		if err != nil {
			return fmt.Errorf("%s %s: %w", r.FFmpeg, c.list, err)
		}
		if !regexp.MustCompile(c.pattern).Match(out) {
			errs = append(errs, fmt.Errorf("no %s %s", c.name, c.kind))
		}
	}
	return errors.Join(errs...)
}
