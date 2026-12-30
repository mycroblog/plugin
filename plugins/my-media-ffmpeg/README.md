# my-media-ffmpeg

A media plugin for [mycroblog/my](https://github.com/mycroblog/my) that removes the metadata of uploaded videos and audio
files with [FFmpeg](https://ffmpeg.org/), on a machine of your choice, in place of the server's built-in processor.

## Why use it

The server processes videos and audio files itself by default (`media_video = native`, `media_audio = native`), with
parsers of its own written in pure Go. This plugin does the same job with FFmpeg:

- **The work runs elsewhere.** Remuxing a 100 MiB video reads and writes all of it; the plugin keeps that off the
  instance.
- **FFmpeg's demuxers and muxers.** The ones most players and video services use, for the files of phones, cameras,
  and editors alike.
- **HEVC videos.** The server refuses HEVC (H.265), such as the "high efficiency" recordings of iPhones, unless its
  plugin of videos converts it. This plugin does: it declares HEVC to the server and converts such a video to H.264.
- **Posters of remote videos.** The server decodes no video, so a video from another server that comes without a poster
  has none. This plugin takes a frame of it, from which the server makes one: see
  [Frames of remote videos](#frames-of-remote-videos).

The server checks each upload with its built-in parsers before it calls the plugin, so the plugin receives the files
the built-in processor accepts: see [Accepted files](#accepted-files).

The plugin **remuxes**: it writes the same video and audio streams again, in the same container, without the metadata.
It transcodes nothing else than an HEVC video track, so the quality and the size stay as they were, and a call takes
about as long as reading the file. An HEVC video takes as long as encoding it: see [HEVC](#hevc).

## Quick start

Run the plugin with Docker, on a Unix socket that the server can reach:

```sh
docker run -d --name my-media-ffmpeg \
  -v /run/my:/run/my \
  ghcr.io/mycroblog/my-media-ffmpeg:0.1 \
  -address unix:///run/my/media-av.sock -socket-mode 0660
```

Point the server at it for videos, audio files, or both, and restart the server:

```sh
MY_MEDIA_VIDEO=plugin
MY_PLUGIN_MEDIA_VIDEO_ADDRESS=unix:///run/my/media-av.sock
MY_MEDIA_AUDIO=plugin
MY_PLUGIN_MEDIA_AUDIO_ADDRESS=unix:///run/my/media-av.sock
```

Check that the server and the plugin understand each other:

```sh
my plugin test --kind probe unix:///run/my/media-av.sock
my plugin test --kind media_video unix:///run/my/media-av.sock
my plugin test --kind media_audio unix:///run/my/media-av.sock
```

The media tests send a short MP4 and an MP3 that hide a location or a title in their metadata, and fail when it comes
back in an output.

This plugin takes videos and audio files only. Leave `media_image` as it is, or point it at
[my-media-imagemagick](../my-media-imagemagick).

## Connecting the server

The plugin listens on one address. Choose one by where the plugin runs:

| The plugin runs | Address | Who may connect |
|---|---|---|
| On the same machine | `unix:///run/my/media-av.sock` | Whoever may write to the socket (`-socket-mode`) |
| On another machine, over a network you do not fully trust | `https://0.0.0.0:9000` | Clients with a certificate of `-tls-client-ca-file`, or with the token of `-token-file` |
| On another machine, on a network that is yours alone | `http://0.0.0.0:8080` | Anyone who can reach the port |

Give the server the same address, with the host it reaches the plugin at, in `plugin_media_video_address` and
`plugin_media_audio_address`.

- **Prefer a Unix socket or `https://`.** Uploads carry their metadata, such as where a video was shot. Over `http://`
  they cross the network in the clear, and nothing proves to the server that it talks to this plugin. The server warns
  at start when you use `http://`.
- **The token.** Put the same token in a file for the plugin (`-token-file`) and in `plugin_media_video_token` and
  `plugin_media_audio_token` (or `MY_PLUGIN_MEDIA_VIDEO_TOKEN_FILE` and `MY_PLUGIN_MEDIA_AUDIO_TOKEN_FILE`) for the
  server. The server sends it over a Unix socket or `https://` only, so the plugin refuses to start with `-token-file`
  and an `http://` address, unless `-behind-tls-proxy` says that a proxy in front of it terminates TLS.
- **Mutual TLS.** Give the plugin `-tls-client-ca-file`, and the server `plugin_media_video_tls_cert_file` and
  `plugin_media_video_tls_key_file` (and the same for audio), signed by that CA.

## Flags

| Flag | Default | Description |
|---|---|---|
| `-address` | (required) | Where to listen: `unix:///path`, `http://host:port`, or `https://host:port`. |
| `-socket-mode` | `0600` | Permissions of the Unix socket. Use `0660` and a shared group when the server runs as another user. |
| `-tls-cert-file`, `-tls-key-file` | | Certificate and key of the plugin. Required with `https://`. |
| `-tls-client-ca-file` | | Accept only clients with a certificate signed by this CA (mutual TLS). |
| `-token-file` | | Accept only requests that carry the token in this file. Not with `http://`, unless `-behind-tls-proxy`. |
| `-behind-tls-proxy` | `false` | The `http://` address is reached only through a proxy that terminates TLS, such as the front end of Cloud Run, so `-token-file` may go with it. |
| `-concurrency` | number of CPUs | Files processed at once. Further calls wait for a free slot. |
| `-ffmpeg`, `-ffprobe` | `ffmpeg`, `ffprobe` | The FFmpeg commands, found in `PATH` unless a path is given. |
| `-hevc` | `true` | Convert HEVC videos to H.264, when FFmpeg can (see [HEVC](#hevc)). With `false`, the server refuses them. |
| `-frames` | `true` | Make the frames that become the posters of remote videos (see [Frames of remote videos](#frames-of-remote-videos)). With `false`, the server downloads no video for a poster, and these videos have none. |
| `-h264-preset` | `veryfast` | The libx264 preset of the conversion: slower ones make smaller files of the same quality, and take longer. |
| `-shutdown-timeout` | `30s` | On `SIGTERM` or `SIGINT`, how long calls in flight may finish. The calls still running then are cancelled, and their files removed, before the plugin exits. |

The server runs at most two video calls and two audio calls at once. Raise `-concurrency` only when several servers
share the plugin.

## What it does with a file

### Accepted files

| File | Container | Codecs |
|---|---|---|
| Video | MP4 (QuickTime `.mov` included), WebM | Video: H.264, VP8, VP9, AV1, and HEVC in MP4 (converted to H.264). Sound: AAC, Opus, Vorbis, MP3. |
| Audio | MP3 | MP3 |
| Audio | Ogg | Vorbis, Opus |
| Audio | M4A (MP4 with sound only) | AAC |
| Audio | WebM | Opus |

The plugin reads the container from the file's content, never from its name. A file in another container is refused as
an unsupported format; a file in an accepted container with a stream in another codec, such as AC-3 or ProRes, is
refused as an unsupported codec.

### Output

- **The body**: the file again, in the container it came in (MP4 stays MP4, WebM stays WebM), with its video and audio
  streams as they were, bit for bit, but an HEVC video, converted to H.264. An MP4 is written with its index at the front, so that browsers can start playing
  it before it has downloaded.
- **The cover**: when an audio file or an MP4 embeds a cover picture (ID3 `APIC`, MP4 `covr`), the plugin returns it as
  a separate output, re-encoded in its own format (JPEG or PNG) so that it carries no metadata either. The server then
  makes its variants as for any image.
- The same file gives the same bytes, so a retried call does not change the output. Upgrading FFmpeg may change them.

### HEVC

The server accepts an HEVC video (`hvc1`, `hev1`, `dvh1`, or `dvhe` in an MP4 or a QuickTime movie) only when its
plugin of videos declares that it converts HEVC, and requires H.264 back. This plugin declares it when `-hevc` is on and
FFmpeg has the HEVC decoder, the `libx264` encoder, and the `zscale` and `tonemap` filters (libzimg), as the image and
the Debian and Ubuntu packages do; otherwise it logs why at start and declares nothing.

- The HEVC track becomes H.264 (High profile, 8-bit 4:2:0) with libx264 at a constant quality (CRF 23), under a
  bitrate that keeps the whole file within the server's size limit; a file whose other streams leave too little room
  is refused as too large. The sound and any other video track are copied.
- An HDR video, HLG or PQ (an iPhone's HDR is Dolby Vision over HLG), is tone-mapped to SDR in BT.709, so that it does
  not play washed out. A rotated video (a phone held upright) comes out with its frames turned.
- The same file gives the same bytes, as for a remux: libx264 runs with a fixed number of threads (8) wherever the
  plugin runs.
- It costs CPU: on 4 cores with `veryfast`, roughly a sixth of the video's length for 1080p at 30 fps and two thirds
  for 4K at 30 fps, more for 60 fps and for busy pictures. A call must end within the server's
  `plugin_media_video_timeout` (4 minutes by default); raise it, choose a faster `-h264-preset`, or give the plugin more
  cores for long 4K videos.

### Frames of remote videos

A server of mycroblog/my v0.5.3 or later asks its plugin of videos (`media_video`) for a still of each video that it
receives from another server without a poster. This plugin declares it (`frames`) and answers with a JPEG:

- The video is an MP4 or a WebM, in any codec that FFmpeg decodes, not only those of an upload.
- The frame is the most representative of those sampled in the first 3 seconds, so that a video that fades in from black
  does not get a black poster. When nothing decodes there, it is the first frame that does.
- It is turned as the video plays, with square pixels, and scaled down to the box the server asks for. An HDR video, HLG
  or PQ, is tone-mapped to SDR when FFmpeg has the `zscale` and `tonemap` filters.
- It carries none of the video's metadata, and the same file gives the same bytes.
- A video of more pixels than the server's limit of an image is refused, to bound what decoding it costs.

The server downloads each such video in full, up to 100 MiB, to send it here: expect the traffic of the videos that your
server receives. `-frames=false` turns this off. The calls count in `-concurrency`, as the others do.

### Metadata

The body keeps only the video and audio streams. Everything else is dropped:

- tags of the file and of each stream: title, artist, album, comments, encoder, creation date;
- locations: the MP4 `©xyz` atom, Apple's QuickTime location keys, and GPS and other telemetry in data tracks (such as
  those of phones and action cameras);
- chapters, subtitles, attachments, timecode tracks, and the embedded cover (returned on its own, as above).

The plugin removes the metadata, not the server: the server checks the format, the codecs, and the size of the output,
but cannot tell that every trace of metadata is gone.

### Where the file goes

- The plugin keeps nothing. It works in a temporary directory of its own (under `TMPDIR`), removed at the end of each
  call, whether the call succeeds or not. A call needs about twice the size of the file there.
- Its logs carry the outcome and the duration of each call, never the file or its metadata.

## When a file is refused

The plugin answers each call with an outcome. The server rejects the upload, as its own processor would, for every
outcome but a temporary failure, which it retries later. A remote video whose frame is refused stays without a poster.

| Outcome | When | The server |
|---|---|---|
| `OUTCOME_OK` | The output follows. | Stores it. |
| `OUTCOME_UNSUPPORTED_FORMAT` | The file is in none of the accepted containers. | Rejects the upload. |
| `OUTCOME_UNSUPPORTED_CODEC` | A video or audio stream is in none of the accepted codecs. | Rejects the upload. |
| `OUTCOME_TOO_LARGE` | The file is longer than the server's limit. | Rejects the upload. |
| `OUTCOME_DIMENSIONS` | The video's pixels or frame rate exceed the server's limits; for a frame, the pixels only. | Rejects the upload. |
| `OUTCOME_TOO_LONG` | The video or audio lasts longer than the server's limit. | Rejects the upload. |
| `OUTCOME_CORRUPT` | The file does not demux. | Rejects the upload. |
| `OUTCOME_TEMPORARY` | FFmpeg failed, the disk is full, or the plugin is shutting down. | Retries later. |

The plugin reads the duration, dimensions, and frame rate with `ffprobe` before it writes anything, so a file over the
limits costs little.

## Debian and Ubuntu package

On Debian 13 (trixie) and Ubuntu 26.04 (resolute), for amd64 and arm64, from the apt repository of the plugins
(<https://plugins.mycroblog.dev>, which says how to add it):

```sh
sudo apt install my-media-ffmpeg
sudoedit /etc/default/my-media-ffmpeg       # its flags, in ARGS, and its variables
sudo systemctl enable --now my-media-ffmpeg
sudo usermod -aG my-media-ffmpeg <the user mycroblog/my runs as>
```

The unit runs the plugin as the user `my-media-ffmpeg`, on the socket `unix:///run/my-media-ffmpeg/plugin.sock`, which
the members of the group `my-media-ffmpeg` may connect to. It does not start on install, and an upgrade restarts it if
it runs. It runs the FFmpeg of the suite: 7.1 on trixie, 8.0 on resolute. Not on noble, whose FFmpeg is 6.

## Running it without Docker

You need FFmpeg 7 or later, with `ffmpeg` and `ffprobe`. To remux, any build will do: it needs no encoders but those of
the cover pictures and the frames (`mjpeg`, `png`). To convert HEVC, it also needs `libx264` and `libzimg` (`--enable-gpl
--enable-libx264 --enable-libzimg`), as the builds of Debian, Ubuntu, and most distributions have.

Build the plugin from a checkout of this repository, which it builds with (its `go.mod` replaces the shared module with
the checkout's), and run it:

```sh
git clone https://github.com/mycroblog/plugin.git
cd plugin/plugins/my-media-ffmpeg
GOWORK=off go build -o my-media-ffmpeg .
./my-media-ffmpeg -address unix:///run/my/media-av.sock
```

## License

[MIT](../../LICENSE). The container image includes FFmpeg, under the LGPL 2.1 or later, or the GPL for builds that
enable GPL components; see the image's `/usr/share/doc/ffmpeg`.
