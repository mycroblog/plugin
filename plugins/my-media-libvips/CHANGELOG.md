# Changelog of my-media-libvips

## 0.6.0 (2026-12-30)

### Features

- follow the plugin protocol of mycroblog/my v0.5.3, with Frame ([3428240](https://github.com/mycroblog/plugin/commit/342824071c4fda493479857e727338292a9d6a98))

### Other changes

- **deps:** bump the docker group across 10 directories with 1 update ([a61daec](https://github.com/mycroblog/plugin/commit/a61daec79c33915a6b1020096d20d6df29d7ce41))

## 0.5.1 (2026-12-17)

### Other changes

- raise Go to 1.27.5 ([4e943fb](https://github.com/mycroblog/plugin/commit/4e943fb18d5b10ad713264400e26e514fa9edf76))

## 0.5.0 (2026-12-10)

### Features

- follow the plugin protocol of mycroblog/my v0.3.0, with Placeholder ([4ee89bc](https://github.com/mycroblog/plugin/commit/4ee89bcf6f8e2934557e293ffee3493992e61e6f))

### Fixes

- refuse libvips before 8.15.2, whose arrayjoin crashed the worker ([a1dcace](https://github.com/mycroblog/plugin/commit/a1dcace0d93daa0d401611d9a120aaea14523ec0))

## 0.4.0 (2026-12-07)

### Features

- follow the plugin protocol of mycroblog/my v0.1.1 ([4e28435](https://github.com/mycroblog/plugin/commit/4e28435648ac8e15e66a7fd14ab92ec2eadbf9e0))
- **my-media-ffmpeg:** convert HEVC videos to H.264 ([70e381d](https://github.com/mycroblog/plugin/commit/70e381d98a58c54141d1ee3b16011d6b10de75bf))

## 0.3.1 (2026-12-05)

### Fixes

- **deb:** build the same keyring package in every release ([12fb9aa](https://github.com/mycroblog/plugin/commit/12fb9aa8ccb3c7ee28302fec77bd45a76cbaee1f))

## 0.3.0 (2026-12-05)

### Features

- release as a Debian package ([ab024a1](https://github.com/mycroblog/plugin/commit/ab024a1856e59b40d496905787754e80eede7fdc))

### Other changes

- release the plugins as Debian packages, from an apt repository in R2 ([e220095](https://github.com/mycroblog/plugin/commit/e220095d046565b300f0b680a0244ff5875b7ca9))

## 0.2.0 (2026-11-29)

### Features

- **server:** accept -token-file on http:// behind a proxy that terminates TLS ([2919de2](https://github.com/mycroblog/plugin/commit/2919de2afb0002d1c34b84d26b4d37adf99bc988))

## 0.1.0 (2026-11-29)

First release.
