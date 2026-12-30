package media

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"

	mediav1 "github.com/mycroblog/plugin/gen/my/plugin/media/v1"
	"github.com/mycroblog/plugin/gen/my/plugin/media/v1/mediav1connect"
)

// images copies the input to every still output, or answers outcome or err when set.
type images struct {
	outcome mediav1.Outcome
	err     error
	dir     string
}

func (p *images) Process(_ context.Context, in Image) (ImageResult, error) {
	p.dir = in.Dir
	if p.err != nil {
		return ImageResult{}, p.err
	}
	if p.outcome != mediav1.Outcome_OUTCOME_UNSPECIFIED {
		return ImageResult{Outcome: p.outcome}, nil
	}
	res := ImageResult{Outcome: mediav1.Outcome_OUTCOME_OK, Width: 3, Height: 2, Blurhash: "LEHV6nWB2yk8"}
	for _, o := range []mediav1.Output{mediav1.Output_OUTPUT_STILL_SMALL, mediav1.Output_OUTPUT_STILL_MEDIUM, mediav1.Output_OUTPUT_STILL_LARGE} {
		res.Outputs = append(res.Outputs, Output{Output: o, Format: mediav1.Format_FORMAT_WEBP, Width: 3, Height: 2, Path: in.Path})
	}
	return res, nil
}

func (p *images) InputFormats() []mediav1.Format {
	return []mediav1.Format{mediav1.Format_FORMAT_HEIC, mediav1.Format_FORMAT_APNG}
}

func TestDescribe(t *testing.T) {
	res, err := newClient(t, Options{Images: &images{}}).Describe(context.Background(), connect.NewRequest(&mediav1.DescribeRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Msg.GetInputFormats(); !slices.Equal(got, []mediav1.Format{mediav1.Format_FORMAT_HEIC, mediav1.Format_FORMAT_APNG}) {
		t.Errorf("input formats = %v", got)
	}

	if got := res.Msg.GetInputVideoCodecs(); len(got) != 0 {
		t.Errorf("input video codecs of a plugin of images = %v", got)
	}

	// A plugin of video and audio declares its codecs, and no format of images.
	res, err = newClient(t, Options{AV: av{}}).Describe(context.Background(), connect.NewRequest(&mediav1.DescribeRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Msg.GetInputVideoCodecs(); !slices.Equal(got, []mediav1.VideoCodec{mediav1.VideoCodec_VIDEO_CODEC_HEVC}) {
		t.Errorf("input video codecs = %v", got)
	}
	if got := res.Msg.GetInputFormats(); len(got) != 0 {
		t.Errorf("input formats of a plugin of video = %v", got)
	}
	if res.Msg.GetFrames() {
		t.Error("a plugin without Frame declares frames")
	}
	res, err = newClient(t, Options{AV: framer{off: true}}).Describe(context.Background(), connect.NewRequest(&mediav1.DescribeRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.GetFrames() {
		t.Error("a plugin whose frames are off declares them")
	}
	res, err = newClient(t, Options{AV: framer{}}).Describe(context.Background(), connect.NewRequest(&mediav1.DescribeRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Msg.GetFrames() {
		t.Error("a plugin with Frame does not declare frames")
	}

	// A plugin of neither declares none: the server keeps the built-in formats and codecs.
	_, err = newClient(t, Options{}).Describe(context.Background(), connect.NewRequest(&mediav1.DescribeRequest{}))
	if connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Errorf("Describe without images or video: %v, want unimplemented", err)
	}
}

func TestDescribeWhileBusy(t *testing.T) {
	// Every slot is taken by a call that waits; Describe still answers.
	p := &blocking{started: make(chan struct{}), release: make(chan struct{})}
	defer close(p.release)
	c := newClient(t, Options{Images: p, Concurrency: 1})
	go func() {
		stream := c.Process(context.Background())
		_ = stream.Send(&mediav1.ProcessRequest{Message: &mediav1.ProcessRequest_Head{Head: head(4)}})
		_ = stream.Send(&mediav1.ProcessRequest{Message: &mediav1.ProcessRequest_Chunk{Chunk: []byte("data")}})
		_ = stream.CloseRequest()
		_, _ = stream.Receive()
	}()
	<-p.started
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Describe(ctx, connect.NewRequest(&mediav1.DescribeRequest{})); err != nil {
		t.Fatalf("Describe while busy: %v", err)
	}
}

// blocking holds its call until release is closed.
type blocking struct {
	images
	started, release chan struct{}
}

func (p *blocking) Process(ctx context.Context, in Image) (ImageResult, error) {
	close(p.started)
	select {
	case <-p.release:
	case <-ctx.Done():
	}
	return ImageResult{Outcome: mediav1.Outcome_OUTCOME_CORRUPT}, nil
}

func newClient(t *testing.T, o Options) mediav1connect.MediaServiceClient {
	t.Helper()
	o.Logger = slog.New(slog.DiscardHandler)
	mux := http.NewServeMux()
	mux.Handle(NewHandler(o))
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return mediav1connect.NewMediaServiceClient(srv.Client(), srv.URL)
}

type received struct {
	head   *mediav1.ProcessResult
	parts  []*mediav1.Part
	bodies [][]byte
}

// process sends head and data in chunks of chunk bytes, and gathers the answer.
func process(t *testing.T, c mediav1connect.MediaServiceClient, head *mediav1.ProcessHead, data []byte, chunk int) (received, error) {
	t.Helper()
	stream := c.Process(context.Background())
	if err := stream.Send(&mediav1.ProcessRequest{Message: &mediav1.ProcessRequest_Head{Head: head}}); err != nil {
		return received{}, err
	}
	for len(data) > 0 {
		n := min(chunk, len(data))
		if err := stream.Send(&mediav1.ProcessRequest{Message: &mediav1.ProcessRequest_Chunk{Chunk: data[:n]}}); err != nil {
			break // the plugin answered early; Receive reports it
		}
		data = data[n:]
	}
	if err := stream.CloseRequest(); err != nil {
		return received{}, err
	}
	var r received
	for {
		res, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return r, stream.CloseResponse()
		}
		if err != nil {
			return r, err
		}
		switch m := res.GetMessage().(type) {
		case *mediav1.ProcessResponse_Head:
			r.head = m.Head
		case *mediav1.ProcessResponse_Part:
			r.parts = append(r.parts, m.Part)
			r.bodies = append(r.bodies, nil)
		case *mediav1.ProcessResponse_Chunk:
			r.bodies[len(r.bodies)-1] = append(r.bodies[len(r.bodies)-1], m.Chunk...)
		}
	}
}

func head(size int64) *mediav1.ProcessHead {
	return &mediav1.ProcessHead{Size: size, Limits: &mediav1.Limits{MaxBytes: 16 << 20}}
}

func TestProcess(t *testing.T) {
	p := &images{}
	c := newClient(t, Options{Images: p})
	data := bytes.Repeat([]byte("0123456789abcdef"), (ChunkSize*5/2)/16) // two and a half chunks

	r, err := process(t, c, head(int64(len(data))), data, ChunkSize)
	if err != nil {
		t.Fatal(err)
	}
	if r.head.GetOutcome() != mediav1.Outcome_OUTCOME_OK || r.head.GetWidth() != 3 || r.head.GetBlurhash() == "" {
		t.Fatalf("head = %v", r.head)
	}
	if len(r.parts) != 3 {
		t.Fatalf("%d parts, want 3", len(r.parts))
	}
	for i, part := range r.parts {
		if part.GetSize() != int64(len(data)) || !bytes.Equal(r.bodies[i], data) {
			t.Errorf("part %v: size %d, %d bytes received, want %d", part.GetOutput(), part.GetSize(), len(r.bodies[i]), len(data))
		}
	}
	if _, err := os.Stat(p.dir); !os.IsNotExist(err) {
		t.Errorf("the directory of the call is left: %v", err)
	}
}

func TestProcessOutcomes(t *testing.T) {
	tests := []struct {
		name string
		p    *images
		head *mediav1.ProcessHead
		want mediav1.Outcome
	}{
		{"refused by the implementation", &images{outcome: mediav1.Outcome_OUTCOME_CORRUPT}, head(4), mediav1.Outcome_OUTCOME_CORRUPT},
		{"failure of the implementation", &images{err: errors.New("magick crashed")}, head(4), mediav1.Outcome_OUTCOME_TEMPORARY},
		{"larger than the limit", &images{}, &mediav1.ProcessHead{Size: 4, Limits: &mediav1.Limits{MaxBytes: 3}}, mediav1.Outcome_OUTCOME_TOO_LARGE},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := process(t, newClient(t, Options{Images: tt.p}), tt.head, []byte("data"), ChunkSize)
			if err != nil {
				t.Fatal(err)
			}
			if r.head.GetOutcome() != tt.want || len(r.parts) != 0 {
				t.Errorf("outcome %v with %d parts, want %v and none", r.head.GetOutcome(), len(r.parts), tt.want)
			}
		})
	}
}

func TestProcessRefusesBadStreams(t *testing.T) {
	c := newClient(t, Options{Images: &images{}})
	for _, tt := range []struct {
		name string
		size int64
		data []byte
	}{
		{"fewer bytes than the head says", 10, []byte("data")},
		{"more bytes than the head says", 2, []byte("data")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := process(t, c, head(tt.size), tt.data, ChunkSize)
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Errorf("err = %v, want InvalidArgument", err)
			}
		})
	}
}

func TestUnimplemented(t *testing.T) {
	_, err := process(t, newClient(t, Options{}), head(4), []byte("data"), ChunkSize)
	if connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Errorf("err = %v, want Unimplemented", err)
	}
}

func TestTempDir(t *testing.T) {
	tmp := t.TempDir()
	p := &images{}
	if _, err := process(t, newClient(t, Options{Images: p, TempDir: tmp}), head(4), []byte("data"), ChunkSize); err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(p.dir) != tmp {
		t.Errorf("the call worked in %s, not under %s", p.dir, tmp)
	}
}

// av returns its input as the body, and a cover, and declares HEVC.
type av struct{}

func (av) InputVideoCodecs() []mediav1.VideoCodec {
	return []mediav1.VideoCodec{mediav1.VideoCodec_VIDEO_CODEC_HEVC}
}

func (av) Remux(_ context.Context, in AV) (AVResult, error) {
	cover := filepath.Join(in.Dir, "cover.png")
	if err := os.WriteFile(cover, []byte("png"), 0o600); err != nil {
		return AVResult{}, err
	}
	return AVResult{Outcome: mediav1.Outcome_OUTCOME_OK, Outputs: []Output{
		{Output: mediav1.Output_OUTPUT_AV_BODY, Format: mediav1.Format_FORMAT_MP3, Path: in.Path},
		{Output: mediav1.Output_OUTPUT_AV_COVER, Format: mediav1.Format_FORMAT_PNG, Width: 1, Height: 1, Path: cover},
	}}, nil
}

func TestRemux(t *testing.T) {
	c := newClient(t, Options{AV: av{}})
	stream := c.Remux(context.Background())
	data := []byte("ID3 and frames")
	for _, m := range []*mediav1.RemuxRequest{
		{Message: &mediav1.RemuxRequest_Head{Head: &mediav1.RemuxHead{Size: int64(len(data)), Kind: mediav1.AVKind_AV_KIND_AUDIO, Limits: &mediav1.AVLimits{MaxBytes: 100 << 20}}}},
		{Message: &mediav1.RemuxRequest_Chunk{Chunk: data}},
	} {
		if err := stream.Send(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := stream.CloseRequest(); err != nil {
		t.Fatal(err)
	}
	var outcome mediav1.Outcome
	bodies := map[mediav1.Output][]byte{}
	var last mediav1.Output
	for {
		res, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch m := res.GetMessage().(type) {
		case *mediav1.RemuxResponse_Head:
			outcome = m.Head.GetOutcome()
		case *mediav1.RemuxResponse_Part:
			last = m.Part.GetOutput()
		case *mediav1.RemuxResponse_Chunk:
			bodies[last] = append(bodies[last], m.Chunk...)
		}
	}
	if outcome != mediav1.Outcome_OUTCOME_OK {
		t.Fatalf("outcome = %v", outcome)
	}
	if !bytes.Equal(bodies[mediav1.Output_OUTPUT_AV_BODY], data) || string(bodies[mediav1.Output_OUTPUT_AV_COVER]) != "png" {
		t.Errorf("outputs = %q", bodies)
	}
}

// placeholders is images that also reads placeholders: the input's length as its width, or outcome or err when set.
type placeholders struct {
	images
	got []byte
}

func (p *placeholders) Placeholder(_ context.Context, in Image) (ImageResult, error) {
	p.dir = in.Dir
	if p.err != nil {
		return ImageResult{}, p.err
	}
	if p.outcome != mediav1.Outcome_OUTCOME_UNSPECIFIED {
		return ImageResult{Outcome: p.outcome}, nil
	}
	var err error
	if p.got, err = os.ReadFile(in.Path); err != nil {
		return ImageResult{}, err
	}
	return ImageResult{Outcome: mediav1.Outcome_OUTCOME_OK, Width: int32(len(p.got)), Height: 2, Blurhash: "LEHV6nWB2yk8"}, nil
}

func placeholder(c mediav1connect.MediaServiceClient, head *mediav1.ProcessHead, data []byte, chunk int) (*mediav1.PlaceholderResponse, error) {
	stream := c.Placeholder(context.Background())
	if err := stream.Send(&mediav1.PlaceholderRequest{Message: &mediav1.PlaceholderRequest_Head{Head: head}}); err != nil {
		return nil, err
	}
	for len(data) > 0 {
		n := min(chunk, len(data))
		if err := stream.Send(&mediav1.PlaceholderRequest{Message: &mediav1.PlaceholderRequest_Chunk{Chunk: data[:n]}}); err != nil {
			break // the plugin answered early; CloseAndReceive reports it
		}
		data = data[n:]
	}
	res, err := stream.CloseAndReceive()
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func TestPlaceholder(t *testing.T) {
	p := &placeholders{}
	data := bytes.Repeat([]byte("0123456789abcdef"), (ChunkSize*3/2)/16) // one and a half chunks
	res, err := placeholder(newClient(t, Options{Images: p}), head(int64(len(data))), data, ChunkSize)
	if err != nil {
		t.Fatal(err)
	}
	if res.GetOutcome() != mediav1.Outcome_OUTCOME_OK || res.GetWidth() != int32(len(data)) || res.GetHeight() != 2 || res.GetBlurhash() != "LEHV6nWB2yk8" {
		t.Errorf("answer = %v", res)
	}
	if !bytes.Equal(p.got, data) {
		t.Errorf("the image the implementation read is %d bytes, not the %d sent", len(p.got), len(data))
	}
	if _, err := os.Stat(p.dir); !os.IsNotExist(err) {
		t.Errorf("the directory of the call is left: %v", err)
	}
}

func TestPlaceholderOutcomes(t *testing.T) {
	for _, tt := range []struct {
		name string
		p    *placeholders
		head *mediav1.ProcessHead
		want mediav1.Outcome
	}{
		{"refused", &placeholders{images: images{outcome: mediav1.Outcome_OUTCOME_CORRUPT}}, head(4), mediav1.Outcome_OUTCOME_CORRUPT},
		{"failed", &placeholders{images: images{err: errors.New("decoder crashed")}}, head(4), mediav1.Outcome_OUTCOME_TEMPORARY},
		{"too large", &placeholders{}, &mediav1.ProcessHead{Size: 4, Limits: &mediav1.Limits{MaxBytes: 3}}, mediav1.Outcome_OUTCOME_TOO_LARGE},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res, err := placeholder(newClient(t, Options{Images: tt.p}), tt.head, []byte("data"), ChunkSize)
			if err != nil {
				t.Fatal(err)
			}
			if res.GetOutcome() != tt.want || res.GetWidth() != 0 || res.GetBlurhash() != "" {
				t.Errorf("answer = %v, want %v alone", res, tt.want)
			}
		})
	}
}

func TestPlaceholderInvalid(t *testing.T) {
	c := newClient(t, Options{Images: &placeholders{}})
	// Fewer bytes than the head says.
	if _, err := placeholder(c, head(5), []byte("data"), ChunkSize); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("a short image: %v, want InvalidArgument", err)
	}
	// A chunk first.
	stream := c.Placeholder(context.Background())
	_ = stream.Send(&mediav1.PlaceholderRequest{Message: &mediav1.PlaceholderRequest_Chunk{Chunk: []byte("data")}})
	if _, err := stream.CloseAndReceive(); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("no head: %v, want InvalidArgument", err)
	}
	// Nothing at all.
	stream = c.Placeholder(context.Background())
	if _, err := stream.CloseAndReceive(); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("no message: %v, want InvalidArgument", err)
	}
}

// Without an ImagePlaceholder, or without images, Placeholder answers Unimplemented, and the server makes it itself.
func TestPlaceholderUnimplemented(t *testing.T) {
	for _, o := range []Options{{Images: &images{}}, {AV: av{}}, {}} {
		_, err := placeholder(newClient(t, o), head(4), []byte("data"), ChunkSize)
		if connect.CodeOf(err) != connect.CodeUnimplemented {
			t.Errorf("%+v: err = %v, want Unimplemented", o, err)
		}
	}
}

// framer is av that also makes frames: its input as the frame, or outcome or err when set.
type framer struct {
	av
	outcome mediav1.Outcome
	err     error
	off     bool
}

func (f framer) MakesFrames() bool { return !f.off }

func (f framer) Frame(_ context.Context, in Video) (FrameResult, error) {
	if f.err != nil {
		return FrameResult{}, f.err
	}
	if f.outcome != mediav1.Outcome_OUTCOME_UNSPECIFIED {
		return FrameResult{Outcome: f.outcome}, nil
	}
	return FrameResult{Outcome: mediav1.Outcome_OUTCOME_OK, Width: 30, Height: 20,
		Frame: Output{Output: mediav1.Output_OUTPUT_FRAME, Format: mediav1.Format_FORMAT_JPEG, Width: 3, Height: 2, Path: in.Path}}, nil
}

// frame sends data as a video, and returns the head, the part, and the bytes of the answer.
func frame(t *testing.T, c mediav1connect.MediaServiceClient, head *mediav1.FrameHead, data []byte) (*mediav1.FrameResult, *mediav1.Part, []byte, error) {
	t.Helper()
	stream := c.Frame(context.Background())
	_ = stream.Send(&mediav1.FrameRequest{Message: &mediav1.FrameRequest_Head{Head: head}})
	_ = stream.Send(&mediav1.FrameRequest{Message: &mediav1.FrameRequest_Chunk{Chunk: data}})
	_ = stream.CloseRequest() // Receive reports what went wrong
	var result *mediav1.FrameResult
	var part *mediav1.Part
	var body []byte
	for {
		res, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return result, part, body, nil
		}
		if err != nil {
			return nil, nil, nil, err
		}
		switch m := res.GetMessage().(type) {
		case *mediav1.FrameResponse_Head:
			result = m.Head
		case *mediav1.FrameResponse_Part:
			if part != nil {
				t.Error("a second part")
			}
			part = m.Part
		case *mediav1.FrameResponse_Chunk:
			body = append(body, m.Chunk...)
		}
	}
}

func TestFrame(t *testing.T) {
	data := []byte("a video")
	// The limits are those of the frame: a video longer than max_bytes is not refused.
	head := &mediav1.FrameHead{Size: int64(len(data)), Limits: &mediav1.Limits{MaxBytes: 3}}
	result, part, body, err := frame(t, newClient(t, Options{AV: framer{}}), head, data)
	if err != nil {
		t.Fatal(err)
	}
	if result.GetOutcome() != mediav1.Outcome_OUTCOME_OK || result.GetWidth() != 30 || result.GetHeight() != 20 {
		t.Errorf("head = %v", result)
	}
	if part.GetOutput() != mediav1.Output_OUTPUT_FRAME || part.GetFormat() != mediav1.Format_FORMAT_JPEG || part.GetWidth() != 3 || part.GetHeight() != 2 || !bytes.Equal(body, data) {
		t.Errorf("part = %v with %q", part, body)
	}

	for _, tt := range []struct {
		f    framer
		want mediav1.Outcome
	}{
		{framer{outcome: mediav1.Outcome_OUTCOME_UNSUPPORTED_CODEC}, mediav1.Outcome_OUTCOME_UNSUPPORTED_CODEC},
		{framer{err: errors.New("ffmpeg crashed")}, mediav1.Outcome_OUTCOME_TEMPORARY},
	} {
		result, part, _, err := frame(t, newClient(t, Options{AV: tt.f}), head, data)
		if err != nil || result.GetOutcome() != tt.want || part != nil {
			t.Errorf("answer = %v, %v, %v, want %v alone", result, part, err, tt.want)
		}
	}
}

func TestFrameInvalid(t *testing.T) {
	head := &mediav1.FrameHead{Size: 5}
	if _, _, _, err := frame(t, newClient(t, Options{AV: framer{}}), head, []byte("data")); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("a short video: %v, want InvalidArgument", err)
	}
	// Without an AVFramer that makes frames, or without AV, Frame answers Unimplemented.
	for _, o := range []Options{{AV: av{}}, {AV: framer{off: true}}, {Images: &images{}}} {
		if _, _, _, err := frame(t, newClient(t, o), head, []byte("video")); connect.CodeOf(err) != connect.CodeUnimplemented {
			t.Errorf("%+v: err = %v, want Unimplemented", o, err)
		}
	}
}
